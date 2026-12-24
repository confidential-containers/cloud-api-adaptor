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
	"flag"
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	provider "github.com/confidential-containers/cloud-api-adaptor/src/cloud-providers"
	confidentialcontainersorgv1alpha1 "github.com/confidential-containers/cloud-api-adaptor/src/peerpod-ctrl/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// PeerPodReconciler reconciles a PeerPod object
type PeerPodReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Providers map[string]provider.Provider
}

const (
	ppFinalizer = "peer.pod/finalizer"
	ppConfigMap = "peer-pods-cm"
	ppSecret    = "peer-pods-secret"

	// peerPodRegistryName is the ConfigMap, in the namespace named by
	// PEERPODS_NAMESPACE, where the cloud-api-adaptor daemon records every
	// instance it creates (instanceID -> UID of the PeerPod CR it created
	// for that instance). See the authorization note in the deletion branch
	// of Reconcile.
	peerPodRegistryName = "peerpods-registry"
)

//+kubebuilder:rbac:groups="",resourceNames=peer-pods-cm;peer-pods-secret,resources=configmaps;secrets,verbs=get

//+kubebuilder:rbac:groups="",resourceNames=byom-ip-pool-state,resources=configmaps,verbs=get;update;patch

//+kubebuilder:rbac:groups="",resourceNames=peerpods-registry,resources=configmaps,verbs=get;update

//+kubebuilder:rbac:groups=confidentialcontainers.org,resources=peerpods,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=confidentialcontainers.org,resources=peerpods/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=confidentialcontainers.org,resources=peerpods/finalizers,verbs=update

func (r *PeerPodReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	pp := confidentialcontainersorgv1alpha1.PeerPod{}

	// Load cloud providers ConfigMap and Secret
	// make sure the matching RBAC rules are set
	if len(r.Providers) == 0 {
		logger.Info("trying to fetch cloud provider configs for peerpod-ctrl")
		if err := r.cloudConfigsGetter(); err != nil {
			// don't requeue, if cloud configs are missing it will requeue later
			logger.Info("cannot fetch cloud configs at the moment", "error", err)
		}
	}

	if err := r.Get(ctx, req.NamespacedName, &pp); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if pp.GetDeletionTimestamp() == nil { // TODO: consider filter events
		// Create or Update events without DeletionTimestamp
		// Check if existing old PeerPod owned by current Pod,
		// and delete it to clean the dangling VM.
		// It may caused by CAA update, unplanned down or crashes
		//
		// Only run the dangling-VM cleanup for CRs authored by the
		// cloud-api-adaptor daemon (a Pod controller owner reference). CRs
		// authored by other users can set arbitrary owner references and
		// must not influence cleanup decisions.
		if hasPodController(&pp) {
			ppList := confidentialcontainersorgv1alpha1.PeerPodList{}
			if err := r.List(ctx, &ppList); err != nil {
				logger.Info("Failed to get PeerPod list", "error", err)
				return ctrl.Result{}, err
			}

			for _, item := range ppList.Items {
				if isOldPeerPod(item, pp) {
					logger.Info("Found old PeerPod object owned by the same Pod", "old PeerPod", item)
					if err := r.Delete(ctx, &item); err != nil {
						logger.Info("Failed to delete old PeerPod", "error", err)
					}
				}
			}
		}

		return ctrl.Result{}, nil
	}

	if controllerutil.ContainsFinalizer(&pp, ppFinalizer) {
		// Authorization: this branch destroys a cloud instance with the
		// operator's cloud credentials. PeerPod CRs are namespaced and live
		// in the namespace of the pod they track, so whoever holds RBAC
		// there (e.g. a namespace editor on an OLM-managed cluster) can
		// author one, including arbitrary spec.instanceID values and forged
		// owner references -- all CR content is client-settable. The one
		// unforgeable identity is the CR's own UID, assigned by the API
		// server and immutable. The daemon records instanceID -> CR UID in
		// the registry ConfigMap in its own namespace (which CR authors
		// cannot write) when it creates both, so this check passes only for
		// the exact CR the daemon created for the exact instance it names.
		// Copying a legitimate (instance, pod) pair into a fresh CR fails,
		// because a fresh CR always gets a fresh UID.
		authorized, err := r.instanceAuthorized(ctx, pp.Spec.InstanceID, string(pp.GetUID()))
		if err != nil {
			// The registry is unreadable (transient error, missing RBAC or
			// unset namespace): fail closed and retry -- no cloud call and
			// no finalizer removal until the registry can be read.
			logger.Error(err, "unable to read the peerpod registry; not deleting the instance", "peerpod", pp.GetName())
			return ctrl.Result{}, err
		}
		if !authorized {
			// Definitive refusal (an attacker-crafted CR, an edited spec, or
			// a legacy CR created before the registry existed): make no
			// cloud call and keep the finalizer, leaving the object in
			// Terminating as a visible marker. Manual intervention is
			// needed to resolve it: an administrator must remove the
			// finalizer and, if a real instance is involved, clean it up in
			// the cloud. Logged as a warning; see also the release notes.
			logger.Info("WARNING: refusing to delete an instance that was not recorded by cloud-api-adaptor for this PeerPod; manual intervention is needed: remove the finalizer to let the object go, and clean up the instance in the cloud if one exists",
				"peerpod", pp.GetName(), "instanceID", pp.Spec.InstanceID)
			return ctrl.Result{}, nil
		}

		logger.Info("deleting instance", "InstanceID", pp.Spec.InstanceID, "CloudProvider", pp.Spec.CloudProvider)
		provider := r.Providers[pp.Spec.CloudProvider]
		if provider == nil {
			p, err := GetProvider(pp.Spec.CloudProvider)
			if err != nil {
				return ctrl.Result{}, err
			}
			r.Providers[pp.Spec.CloudProvider] = p
			provider = p
		}
		if err := provider.DeleteInstance(ctx, pp.Spec.InstanceID); err != nil {
			return ctrl.Result{}, err
		}

		// The instance is gone; forget its registry entry so it cannot
		// authorize anything again. Best effort.
		if err := r.removeRegistryEntry(ctx, pp.Spec.InstanceID); err != nil {
			logger.Error(err, "failed to remove the deleted instance from the peerpod registry", "instanceID", pp.Spec.InstanceID)
		}

		controllerutil.RemoveFinalizer(&pp, ppFinalizer)
		if err := r.Update(ctx, &pp); err != nil {
			if !apierrors.IsNotFound(err) { // object exist but fail to update, try again
				return ctrl.Result{}, err
			}
		}

		logger.Info("instance deleted", "InstanceID", pp.Spec.InstanceID, "CloudProvider", pp.Spec.CloudProvider)
	}

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *PeerPodReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&confidentialcontainersorgv1alpha1.PeerPod{}).
		Complete(r)
}

func (r *PeerPodReconciler) cloudConfigsGetter() error {
	peerpodscm := corev1.ConfigMap{}
	peerpodssecret := corev1.Secret{}
	ns := os.Getenv("PEERPODS_NAMESPACE")
	if ns == "" {
		return fmt.Errorf("PEERPODS_NAMESPACE is not set")
	}

	var cmErr error
	if cmErr = r.Get(context.TODO(), types.NamespacedName{Name: ppConfigMap, Namespace: ns}, &peerpodscm); cmErr == nil {
		// set all configs as env vars to make sure all the required vars for auth are set
		for k, v := range peerpodscm.Data {
			os.Setenv(k, v)
		}
	}

	var secretErr error
	if secretErr = r.Get(context.TODO(), types.NamespacedName{Name: ppSecret, Namespace: ns}, &peerpodssecret); secretErr == nil {
		for k, v := range peerpodssecret.Data {
			os.Setenv(k, string(v))
		}
	}

	if peerpodscm.Data == nil && peerpodssecret.Data == nil {
		return fmt.Errorf("ConfigMap Error: %v, Secret Error: %v", cmErr, secretErr)
	}

	return nil
}

func GetProvider(cloudName string) (provider.Provider, error) {
	if cloud := provider.Get(cloudName); cloud != nil {
		// Load cloud provider configuration from environment variables.
		//
		// cloudConfigsGetter() has already populated os.Environ() with values from
		// the peer-pods-cm ConfigMap and peer-pods-secret Secret (e.g., AZURE_CLIENT_ID,
		// AWS_ACCESS_KEY_ID, etc.).
		//
		// ParseCmd() reads these environment variables and populates the provider's
		// configuration struct. We pass a dummy FlagSet because peerpod-ctrl doesn't
		// use command-line flags - it only needs environment variable loading, which
		// happens as a side effect of ParseCmd() during flag registration.
		dummyFlags := flag.NewFlagSet(cloudName, flag.ContinueOnError)
		cloud.ParseCmd(dummyFlags)

		provider, err := cloud.NewProvider()
		if err != nil {
			return nil, err
		}
		return provider, nil
	}

	return nil, fmt.Errorf("%s cloud provider not supported", cloudName)
}

func isOldPeerPod(pp, cur confidentialcontainersorgv1alpha1.PeerPod) bool {
	// Owner references are user-settable: PeerPods not authored by the
	// cloud-api-adaptor daemon may have none at all, so extract the
	// controller reference instead of indexing blindly.
	ppOwner := metav1.GetControllerOf(&pp)
	curOwner := metav1.GetControllerOf(&cur)
	if ppOwner == nil || curOwner == nil {
		return false
	}
	return ppOwner.UID == curOwner.UID && // Same owner
		pp.UID != cur.UID && // Not cur itself
		pp.CreationTimestamp.Before(&cur.CreationTimestamp) // Created before cur
}

// hasPodController reports whether the PeerPod carries a controller owner
// reference of kind Pod, i.e. was authored by the cloud-api-adaptor daemon
// which sets the pod as controller of every PeerPod it creates.
func hasPodController(pp *confidentialcontainersorgv1alpha1.PeerPod) bool {
	owner := metav1.GetControllerOf(pp)
	return owner != nil && owner.Kind == corev1.SchemeGroupVersion.WithKind("Pod").Kind
}

// instanceAuthorized reports whether the cloud-api-adaptor daemon recorded
// that it created instanceID for the PeerPod CR with the given UID.
func (r *PeerPodReconciler) instanceAuthorized(ctx context.Context, instanceID, peerPodUID string) (bool, error) {
	ns := os.Getenv("PEERPODS_NAMESPACE")
	if ns == "" {
		return false, fmt.Errorf("PEERPODS_NAMESPACE is not set")
	}
	if instanceID == "" || peerPodUID == "" {
		return false, nil
	}

	registry := corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Name: peerPodRegistryName, Namespace: ns}, &registry); err != nil {
		if apierrors.IsNotFound(err) {
			// No registry: nothing was ever recorded, so nothing is authorized.
			return false, nil
		}
		return false, err
	}

	return registry.Data[instanceID] == peerPodUID, nil
}

// removeRegistryEntry forgets a recorded instance after its deletion
// succeeded, so it cannot authorize anything again.
func (r *PeerPodReconciler) removeRegistryEntry(ctx context.Context, instanceID string) error {
	ns := os.Getenv("PEERPODS_NAMESPACE")
	if ns == "" {
		return fmt.Errorf("PEERPODS_NAMESPACE is not set")
	}

	registry := corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Name: peerPodRegistryName, Namespace: ns}, &registry); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if _, ok := registry.Data[instanceID]; !ok {
		return nil
	}
	delete(registry.Data, instanceID)
	if err := r.Update(ctx, &registry); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			// Someone else removed or updated the registry concurrently;
			// the entry's authorization cannot outlive this instance anyway.
			return nil
		}
		return err
	}
	return nil
}
