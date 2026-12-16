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
	// The fake client does not assign UIDs or creation timestamps; the
	// timestamp is needed for the dangling-VM comparison in isOldPeerPod.
	return &confidentialcontainersorgv1alpha1.PeerPod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       tenantNamespace,
			UID:             types.UID("uid-" + name),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(podFor(ownerPodUID), corev1.SchemeGroupVersion.WithKind("Pod"))},
			CreationTimestamp: metav1.NewTime(
				time.Now().Add(-createdAgo)),
		},
		Spec: confidentialcontainersorgv1alpha1.PeerPodSpec{CloudProvider: "fake", InstanceID: instanceID},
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

// A PeerPod CR authored by anyone other than the cloud-api-adaptor daemon
// (no owner reference) used to panic the reconciler in isOldPeerPod
// (unchecked OwnerReferences[0] access) whenever any other PeerPod existed.
// It must not panic, and must not trigger the dangling cleanup of other
// pods' CRs.
func TestUnownedPeerPodCreateIsIgnoredWithoutPanic(t *testing.T) {
	t.Setenv("PEERPODS_NAMESPACE", "caa-system")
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

	cl := fake.NewClientBuilder().WithScheme(sch).WithObjects(dangling, unowned).Build()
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
