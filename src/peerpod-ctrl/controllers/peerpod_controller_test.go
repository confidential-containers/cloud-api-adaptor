/*
Copyright Confidential Containers Contributors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	provider "github.com/confidential-containers/cloud-api-adaptor/src/cloud-providers"
	"github.com/confidential-containers/cloud-api-adaptor/src/cloud-providers/util/cloudinit"
	confidentialcontainersorgv1alpha1 "github.com/confidential-containers/cloud-api-adaptor/src/peerpod-ctrl/api/v1alpha1"
)

const (
	// The namespace where the PeerPod CRs live and where a tenant holds RBAC.
	tenantNamespace = "tenant-project"
	// The namespace where the cloud-api-adaptor daemon runs and the
	// registry ConfigMap lives; tenant RBAC does not reach it.
	daemonNamespace = "caa-system"
)

// recordingProvider is a fake cloud provider that records DeleteInstance
// calls, so tests can assert which instance IDs the reconciler tried to
// delete.
type recordingProvider struct {
	mu      sync.Mutex
	deleted []string
}

var _ provider.Provider = (*recordingProvider)(nil)

func (p *recordingProvider) CreateInstance(context.Context, string, string, cloudinit.CloudConfigGenerator, provider.InstanceTypeSpec) (*provider.Instance, error) {
	return &provider.Instance{ID: "created"}, nil
}

func (p *recordingProvider) DeleteInstance(_ context.Context, instanceID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deleted = append(p.deleted, instanceID)
	return nil
}

func (p *recordingProvider) Teardown() error       { return nil }
func (p *recordingProvider) ConfigVerifier() error { return nil }

func (p *recordingProvider) deletedInstances() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.deleted...)
}

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sch := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(sch))
	utilruntime.Must(confidentialcontainersorgv1alpha1.AddToScheme(sch))
	return sch
}

func podFor(ownerPodUID string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "owner-pod",
			Namespace: tenantNamespace,
			UID:       types.UID(ownerPodUID),
		},
	}
}

func ownedPeerPod(name, instanceID, ownerPodUID string, createdAgo time.Duration) *confidentialcontainersorgv1alpha1.PeerPod {
	// The fake client does not assign UIDs or creation timestamps; both are
	// needed for the dangling-VM comparison in isOldPeerPod and for the
	// registry (which binds instanceID -> CR UID).
	return &confidentialcontainersorgv1alpha1.PeerPod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       tenantNamespace,
			UID:             types.UID("uid-" + name),
			Finalizers:      []string{ppFinalizer},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(podFor(ownerPodUID), corev1.SchemeGroupVersion.WithKind("Pod"))},
			CreationTimestamp: metav1.NewTime(
				time.Now().Add(-createdAgo)),
		},
		Spec: confidentialcontainersorgv1alpha1.PeerPodSpec{CloudProvider: "fake", InstanceID: instanceID},
	}
}

func registryConfigMap(t *testing.T, entries map[string]string) *corev1.ConfigMap {
	t.Helper()
	// Entries are instanceID -> UID of the PeerPod CR the daemon created.
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: peerPodRegistryName, Namespace: daemonNamespace},
		Data:       entries,
	}
}

func newReconciler(cl client.Client, sch *runtime.Scheme) *PeerPodReconciler {
	return &PeerPodReconciler{
		Client: cl,
		Scheme: sch,
		// Pre-populated so tests do not depend on cloud provider
		// credentials; the reconciler only reaches DeleteInstance through
		// this map.
		Providers: map[string]provider.Provider{"fake": &recordingProvider{}},
	}
}

// deleteObject simulates a user or garbage-collection deleting the object:
// the API server sets deletionTimestamp and holds the object because of its
// finalizer.
func deleteObject(t *testing.T, ctx context.Context, cl client.Client, obj client.Object) {
	t.Helper()
	if err := cl.Delete(ctx, obj); err != nil {
		t.Fatalf("failed to delete %s: %v", obj.GetName(), err)
	}
}

func reconcile(t *testing.T, ctx context.Context, r *PeerPodReconciler, name string) (ctrl.Result, error) {
	t.Helper()
	return r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: tenantNamespace, Name: name},
	})
}

func mustGetPeerPod(t *testing.T, ctx context.Context, cl client.Client, name string) *confidentialcontainersorgv1alpha1.PeerPod {
	t.Helper()
	pp := &confidentialcontainersorgv1alpha1.PeerPod{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: tenantNamespace, Name: name}, pp); err != nil {
		t.Fatalf("failed to get PeerPod %s: %v", name, err)
	}
	return pp
}

// finalizerCleared asserts that the reconciler removed the finalizer. Once
// the finalizer is gone, the object may either remain readable or have been
// reaped (the fake client, like the API server, removes it once deletion is
// no longer blocked).
func finalizerCleared(t *testing.T, ctx context.Context, cl client.Client, name string) {
	t.Helper()
	pp := &confidentialcontainersorgv1alpha1.PeerPod{}
	err := cl.Get(ctx, types.NamespacedName{Namespace: tenantNamespace, Name: name}, pp)
	if err != nil {
		// The object was reaped once the deletion stopped being blocked:
		// the finalizer is gone, which is what this check asserts.
		if client.IgnoreNotFound(err) == nil {
			return
		}
		t.Fatalf("failed to get PeerPod %s: %v", name, err)
	}
	for _, f := range pp.GetFinalizers() {
		if f == ppFinalizer {
			t.Fatalf("expected the %s finalizer to be removed from %s", ppFinalizer, name)
		}
	}
}

// finalizerRetained asserts that the reconciler kept the finalizer, so the
// object stays in Terminating as a visible marker that manual intervention
// is needed.
func finalizerRetained(t *testing.T, ctx context.Context, cl client.Client, name string) {
	t.Helper()
	pp := mustGetPeerPod(t, ctx, cl, name)
	if pp.GetDeletionTimestamp() == nil {
		t.Fatalf("expected PeerPod %s to be held in Terminating", name)
	}
	for _, f := range pp.GetFinalizers() {
		if f == ppFinalizer {
			return
		}
	}
	t.Fatalf("expected the %s finalizer to be retained on %s", ppFinalizer, name)
}

// A PeerPod CR authored by anyone other than the cloud-api-adaptor daemon
// must never trigger a cloud instance deletion, even though it carries the
// finalizer and deletion timestamp that arm the deletion branch. This is the
// regression test for a namespace-level user terminating an arbitrary cloud
// instance by supplying spec.cloudProvider + spec.instanceID. The refusal
// makes no cloud call and keeps the finalizer, leaving the object stuck in
// Terminating as a visible marker that manual intervention is needed.
func TestAttackerAuthoredPeerPodDoesNotDeleteInstances(t *testing.T) {
	t.Setenv("PEERPODS_NAMESPACE", daemonNamespace)
	ctx := context.Background()
	sch := newTestScheme(t)

	attackerCR := &confidentialcontainersorgv1alpha1.PeerPod{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "attacker-crafted",
			Namespace:  tenantNamespace,
			UID:        types.UID("uid-attacker-crafted"),
			Finalizers: []string{ppFinalizer},
		},
		Spec: confidentialcontainersorgv1alpha1.PeerPodSpec{CloudProvider: "fake", InstanceID: "i-0victiminstance"},
	}
	// A legitimate entry exists, but for a different CR.
	registry := registryConfigMap(t, map[string]string{"i-0legitimate": "uid-legit-cr"})

	cl := fake.NewClientBuilder().WithScheme(sch).WithObjects(attackerCR, registry).Build()
	r := newReconciler(cl, sch)

	deleteObject(t, ctx, cl, attackerCR)

	if _, err := reconcile(t, ctx, r, "attacker-crafted"); err != nil {
		t.Fatalf("reconcile returned an error: %v", err)
	}

	fp := r.Providers["fake"].(*recordingProvider)
	if got := fp.deletedInstances(); len(got) != 0 {
		t.Fatalf("DeleteInstance was called for an attacker-authored PeerPod: %v", got)
	}

	// The refusal must keep the object in Terminating as a visible marker.
	finalizerRetained(t, ctx, cl, "attacker-crafted")
}

// A CR whose spec.instanceID was never recorded (e.g. edited after creation,
// or a guessed instance ID) must be refused, without a cloud call.
func TestUnrecordedInstanceIsRefused(t *testing.T) {
	t.Setenv("PEERPODS_NAMESPACE", daemonNamespace)
	ctx := context.Background()
	sch := newTestScheme(t)

	legitCR := ownedPeerPod("legit-cr", "i-0legitimate", "pod-uid-1", time.Hour)
	registry := registryConfigMap(t, map[string]string{"i-0other": "uid-other-cr"})

	cl := fake.NewClientBuilder().WithScheme(sch).WithObjects(legitCR, registry).Build()
	r := newReconciler(cl, sch)

	deleteObject(t, ctx, cl, legitCR)

	if _, err := reconcile(t, ctx, r, "legit-cr"); err != nil {
		t.Fatalf("reconcile returned an error: %v", err)
	}

	fp := r.Providers["fake"].(*recordingProvider)
	if got := fp.deletedInstances(); len(got) != 0 {
		t.Fatalf("DeleteInstance was called for an unrecorded instance ID: %v", got)
	}
	finalizerRetained(t, ctx, cl, "legit-cr")
}

// The registry binds an instance to the UID of the exact CR the daemon
// created. Copying a legitimate (instance, pod) pair into a fresh CR -- even
// with a forged owner reference to the victim pod -- must be refused,
// because the fresh CR gets a fresh UID. This is the copy-attack regression
// test for the CR-UID design.
func TestCopiedPairInFreshCRIsRefused(t *testing.T) {
	t.Setenv("PEERPODS_NAMESPACE", daemonNamespace)
	ctx := context.Background()
	sch := newTestScheme(t)

	// forged-cr claims the same instance as legit-cr (registry says
	// i-0legitimate belongs to uid-legit-cr), with a matching owner
	// reference -- but it is a different CR object with a different UID.
	forgedCR := ownedPeerPod("forged-cr", "i-0legitimate", "pod-uid-1", time.Hour)
	registry := registryConfigMap(t, map[string]string{"i-0legitimate": "uid-legit-cr"})

	cl := fake.NewClientBuilder().WithScheme(sch).WithObjects(forgedCR, registry).Build()
	r := newReconciler(cl, sch)

	deleteObject(t, ctx, cl, forgedCR)

	if _, err := reconcile(t, ctx, r, "forged-cr"); err != nil {
		t.Fatalf("reconcile returned an error: %v", err)
	}

	fp := r.Providers["fake"].(*recordingProvider)
	if got := fp.deletedInstances(); len(got) != 0 {
		t.Fatalf("DeleteInstance was called for an instance recorded for a different PeerPod: %v", got)
	}
	finalizerRetained(t, ctx, cl, "forged-cr")
}

// The legitimate path: the daemon created i-0legitimate and recorded it
// against this CR's UID; the PeerPod CR is deleted; the instance is cleaned
// up and the registry entry forgotten.
func TestRecordedInstanceIsDeleted(t *testing.T) {
	t.Setenv("PEERPODS_NAMESPACE", daemonNamespace)
	ctx := context.Background()
	sch := newTestScheme(t)

	legitCR := ownedPeerPod("legit-cr", "i-0legitimate", "pod-uid-1", time.Hour)
	registry := registryConfigMap(t, map[string]string{"i-0legitimate": "uid-legit-cr"})

	cl := fake.NewClientBuilder().WithScheme(sch).WithObjects(legitCR, registry).Build()
	r := newReconciler(cl, sch)

	deleteObject(t, ctx, cl, legitCR)

	if _, err := reconcile(t, ctx, r, "legit-cr"); err != nil {
		t.Fatalf("reconcile returned an error: %v", err)
	}

	fp := r.Providers["fake"].(*recordingProvider)
	if got := fp.deletedInstances(); len(got) != 1 || got[0] != "i-0legitimate" {
		t.Fatalf("DeleteInstance calls = %v, want [i-0legitimate]", got)
	}

	// The registry entry must be forgotten so it cannot authorize anything
	// again.
	cm := &corev1.ConfigMap{}
	if err := cl.Get(ctx, types.NamespacedName{Name: peerPodRegistryName, Namespace: daemonNamespace}, cm); err != nil {
		t.Fatalf("failed to get the registry: %v", err)
	}
	if _, ok := cm.Data["i-0legitimate"]; ok {
		t.Fatal("expected the registry entry to be removed after the instance was deleted")
	}

	// The finalizer must be removed so the PeerPod CR can go away.
	finalizerCleared(t, ctx, cl, "legit-cr")
}

// The dangling-VM cleanup on create/update events: when a new PeerPod CR
// appears for a restarted sandbox, an older CR controlled by the same pod is
// deleted. This behavior must survive the provenance guard.
func TestDanglingCleanupIsPreservedForOwnedPeerPods(t *testing.T) {
	t.Setenv("PEERPODS_NAMESPACE", daemonNamespace)
	ctx := context.Background()
	sch := newTestScheme(t)

	oldCR := ownedPeerPod("old-cr", "i-0old", "pod-uid-1", 2*time.Hour)
	newCR := ownedPeerPod("new-cr", "i-0new", "pod-uid-1", time.Hour)
	registry := registryConfigMap(t, map[string]string{
		"i-0old": "uid-old-cr",
		"i-0new": "uid-new-cr",
	})

	cl := fake.NewClientBuilder().WithScheme(sch).WithObjects(oldCR, newCR, registry).Build()
	r := newReconciler(cl, sch)

	if _, err := reconcile(t, ctx, r, "new-cr"); err != nil {
		t.Fatalf("reconcile returned an error: %v", err)
	}

	// The old CR must have been deleted (held in Terminating by its
	// finalizer, which the deletion branch will process next).
	old := mustGetPeerPod(t, ctx, cl, "old-cr")
	if old.GetDeletionTimestamp() == nil {
		t.Fatal("expected the dangling old PeerPod CR to be deleted")
	}
}

// An attacker-authored CR without owner references used to panic the
// reconciler in isOldPeerPod (unchecked OwnerReferences[0] access) whenever
// any other PeerPod existed. It must be ignored instead, and must not
// trigger the dangling cleanup of other pods' CRs.
func TestUnownedPeerPodCreateIsIgnoredWithoutPanic(t *testing.T) {
	t.Setenv("PEERPODS_NAMESPACE", daemonNamespace)
	ctx := context.Background()
	sch := newTestScheme(t)

	dangling := ownedPeerPod("dangling-cr", "i-0old", "pod-uid-1", 2*time.Hour)
	unowned := &confidentialcontainersorgv1alpha1.PeerPod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "unowned-cr",
			Namespace: tenantNamespace,
		},
		Spec: confidentialcontainersorgv1alpha1.PeerPodSpec{CloudProvider: "fake", InstanceID: "i-0whatever"},
	}
	registry := registryConfigMap(t, map[string]string{"i-0old": "uid-dangling-cr"})

	cl := fake.NewClientBuilder().WithScheme(sch).WithObjects(dangling, unowned, registry).Build()
	r := newReconciler(cl, sch)

	if _, err := reconcile(t, ctx, r, "unowned-cr"); err != nil {
		t.Fatalf("reconcile returned an error: %v", err)
	}

	// The unowned CR must not influence cleanup decisions: the dangling CR
	// of another pod stays untouched.
	d := mustGetPeerPod(t, ctx, cl, "dangling-cr")
	if d.GetDeletionTimestamp() != nil {
		t.Fatal("an unowned PeerPod must not trigger deletion of other pods' PeerPods")
	}

	fp := r.Providers["fake"].(*recordingProvider)
	if got := fp.deletedInstances(); len(got) != 0 {
		t.Fatalf("DeleteInstance was called for an unowned PeerPod: %v", got)
	}
}

// If the registry cannot be read because PEERPODS_NAMESPACE is unset (or the
// read fails), the deletion must fail closed with a retryable error: no
// cloud call, and no finalizer removal that would silently skip cleanup.
func TestUnreadableRegistryFailsClosed(t *testing.T) {
	t.Setenv("PEERPODS_NAMESPACE", "")
	ctx := context.Background()
	sch := newTestScheme(t)

	legitCR := ownedPeerPod("legit-cr", "i-0legitimate", "pod-uid-1", time.Hour)
	registry := registryConfigMap(t, map[string]string{"i-0legitimate": "uid-legit-cr"})

	cl := fake.NewClientBuilder().WithScheme(sch).WithObjects(legitCR, registry).Build()
	r := newReconciler(cl, sch)

	deleteObject(t, ctx, cl, legitCR)

	if _, err := reconcile(t, ctx, r, "legit-cr"); err == nil {
		t.Fatal("expected an error when the registry namespace is unset, so the deletion is retried and not silently skipped")
	}

	fp := r.Providers["fake"].(*recordingProvider)
	if got := fp.deletedInstances(); len(got) != 0 {
		t.Fatalf("DeleteInstance was called despite the unreadable registry: %v", got)
	}

	// The finalizer must remain so a later, readable-registry reconcile can
	// still perform the authorized cleanup.
	finalizerRetained(t, ctx, cl, "legit-cr")
}
