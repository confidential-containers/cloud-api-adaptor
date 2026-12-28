// (C) Copyright Confidential Containers Contributors
// SPDX-License-Identifier: Apache-2.0

package k8sops

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"

	peerPodV1alpha1 "github.com/confidential-containers/cloud-api-adaptor/src/peerpod-ctrl/api/v1alpha1"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
)

var logger = log.New(log.Writer(), "[util/k8sops] ", log.LstdFlags|log.Lmsgprefix)
var ppFinalizer string = "peer.pod/finalizer"

// peerPodsRegistryName is the ConfigMap, in the namespace this daemon runs
// in, where every instance this daemon creates is recorded as
// instanceID -> UID of the PeerPod custom resource the daemon created for
// it. The peerpod-ctrl reconciler consults it before deleting an instance
// on PeerPod deletion, so that only the exact PeerPod CR the daemon
// authored can cause its instance to be deleted.
//
// PeerPod CRs intentionally live in the namespace of the pod they track and
// can therefore be created by whoever holds RBAC in that namespace; their
// content -- including owner references -- must not be trusted as
// authorization for cloud API calls, because all of it is client-settable
// and forgeable. A CR's UID, however, is assigned by the API server, is
// immutable, and cannot be chosen by a client: it is the unforgeable
// identity for this check. This ConfigMap is the trust anchor: no tenant
// RBAC reaches the daemon namespace, so only this daemon can bind an
// instanceID to a PeerPod CR UID.
const peerPodsRegistryName = "peerpods-registry"

type PeerPodService struct {
	client        *kubernetes.Clientset
	uclient       *rest.RESTClient // use generated client instead
	cloudProvider string
	podToPP       map[string]string // map Pod UID to owned PeerPod Name
	mutex         sync.Mutex
}

func NewPeerPodService() (*PeerPodService, error) {
	cloudProvider := os.Getenv("CLOUD_PROVIDER") // TODO: don't get from env var directly
	if cloudProvider == "" {
		return nil, errors.New("NewPeerPodService: failed to get cloudProvider")
	}

	config, err := getKubeConfig()
	if err != nil {
		return nil, fmt.Errorf("NewPeerPodService: failed to get config: %w", err)
	}

	clientset, err := getClient(config)
	if err != nil {
		return nil, fmt.Errorf("NewPeerPodService: failed to create clientset: %w", err)
	}
	config.GroupVersion = &schema.GroupVersion{Group: peerPodV1alpha1.GroupVersion.Group, Version: peerPodV1alpha1.GroupVersion.Version}
	config.NegotiatedSerializer = scheme.Codecs.WithoutConversion()
	config.APIPath = "/apis"
	restClient, err := rest.UnversionedRESTClientFor(config)
	if err != nil {
		return nil, fmt.Errorf("NewPeerPodService: failed to create UnversionedRESTClient: %s", err)
	}
	logger.Printf("initialized PeerPodService")
	return &PeerPodService{client: clientset, uclient: restClient, cloudProvider: cloudProvider, podToPP: make(map[string]string)}, nil
}

func (s *PeerPodService) newPeerPod(pod *v1.Pod, instanceID string) *peerPodV1alpha1.PeerPod {
	pp := peerPodV1alpha1.PeerPod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: peerPodV1alpha1.GroupVersion.Group + "/" + peerPodV1alpha1.GroupVersion.Version,
			Kind:       "PeerPod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:       pod.Name + "-resource-" + rand.String(5),
			Namespace:  pod.Namespace,
			Finalizers: []string{ppFinalizer},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(pod, v1.SchemeGroupVersion.WithKind("Pod")),
			},
		},
		Spec: peerPodV1alpha1.PeerPodSpec{
			InstanceID:    string(instanceID),
			CloudProvider: s.cloudProvider,
		},
	}
	// Explicitly false: PeerPod cleanup is self-contained (the CR carries the
	// instance ID and the registry binds it to the CR), so a PeerPod stuck
	// in Terminating must never block foreground deletion of its owner pod.
	*pp.ObjectMeta.OwnerReferences[0].BlockOwnerDeletion = false
	return &pp
}

// upsertRegistryEntry records that this daemon created instanceID for the
// PeerPod CR with the given UID.
func (s *PeerPodService) upsertRegistryEntry(instanceID, peerPodUID string) error {
	ns, err := GetCurrentNamespace()
	if err != nil {
		return fmt.Errorf("could not detect the namespace for the peerpod registry: %w", err)
	}

	update := func() error {
		cm, err := s.client.CoreV1().ConfigMaps(ns).Get(context.TODO(), peerPodsRegistryName, metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			cm = &v1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: peerPodsRegistryName, Namespace: ns},
				Data:       map[string]string{instanceID: peerPodUID},
			}
			_, err = s.client.CoreV1().ConfigMaps(ns).Create(context.TODO(), cm, metav1.CreateOptions{})
			return err
		}
		if err != nil {
			return err
		}
		if cm.Data == nil {
			cm.Data = make(map[string]string)
		}
		if cm.Data[instanceID] == peerPodUID {
			return nil
		}
		cm.Data[instanceID] = peerPodUID
		_, err = s.client.CoreV1().ConfigMaps(ns).Update(context.TODO(), cm, metav1.UpdateOptions{})
		return err
	}

	// The daemon runs once per node; several replicas may concurrently
	// create instances and update the shared registry.
	return retry.OnError(retry.DefaultBackoff, func(err error) bool {
		return k8serrors.IsConflict(err) || k8serrors.IsAlreadyExists(err)
	}, update)
}

// removeRegistryEntry forgets a recorded instance, e.g. after the instance
// was deleted normally through the teardown path.
func (s *PeerPodService) removeRegistryEntry(instanceID string) error {
	ns, err := GetCurrentNamespace()
	if err != nil {
		return fmt.Errorf("could not detect the namespace for the peerpod registry: %w", err)
	}

	remove := func() error {
		cm, err := s.client.CoreV1().ConfigMaps(ns).Get(context.TODO(), peerPodsRegistryName, metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			// Nothing recorded; nothing to forget.
			return nil
		}
		if err != nil {
			return err
		}
		if _, ok := cm.Data[instanceID]; !ok {
			return nil
		}
		delete(cm.Data, instanceID)
		_, err = s.client.CoreV1().ConfigMaps(ns).Update(context.TODO(), cm, metav1.UpdateOptions{})
		return err
	}

	return retry.OnError(retry.DefaultBackoff, k8serrors.IsConflict, remove)
}

func (s *PeerPodService) getPod(podname string, podns string) (*v1.Pod, error) {
	pod, err := s.client.CoreV1().Pods(podns).Get(context.TODO(), podname, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return pod, nil
}

// make the pod an owner of a PeerPod
func (s *PeerPodService) OwnPeerPod(podname string, podns string, instanceID string) error {
	pod, err := s.getPod(podname, podns)
	if err != nil {
		return err
	}

	pp := s.newPeerPod(pod, instanceID)
	result := peerPodV1alpha1.PeerPod{}
	err = s.uclient.Post().Namespace(pod.Namespace).Resource("peerPods").Body(pp).Do(context.TODO()).Into(&result)
	if err != nil {
		return err
	}
	// Bind the instance to the UID of the PeerPod CR just created, so the
	// reconciler can later verify that a CR requesting this instance's
	// deletion is the very object the daemon created (CR UIDs are
	// server-assigned and unforgeable; a copied pair in a fresh CR fails
	// because a fresh CR always gets a fresh UID). Best effort: on write
	// failure the CR is still tracked (podToPP below), but its cleanup will
	// be refused and the instance may require manual cloud cleanup.
	if err := s.upsertRegistryEntry(instanceID, string(result.UID)); err != nil {
		logger.Printf("failed to record instance %s in the peerpod registry: %v (PeerPod cleanup will be refused and the instance may need manual cleanup)", instanceID, err)
	}

	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.podToPP[string(pod.UID)] = string(pp.Name)
	logger.Printf("%s is now owning a PeerPod object", podname)
	return nil
}

// remove finalizer from PeerPod
func (s *PeerPodService) ReleasePeerPod(podname string, podns string, instanceID string) error {
	pod, err := s.getPod(podname, podns)
	if err != nil {
		return err
	}

	s.mutex.Lock()
	defer s.mutex.Unlock()
	ownedPPName, ok := s.podToPP[string(pod.UID)]
	if !ok {
		return errors.New("pod to PeerPod mapping not found")
	}
	result := peerPodV1alpha1.PeerPod{}
	patch := []byte(`[{"op": "remove", "path": "/metadata/finalizers"}]`)
	err = s.uclient.Patch(types.JSONPatchType).Name(ownedPPName).Namespace(podns).Resource("peerPods").Body(patch).Do(context.TODO()).Into(&result)
	if err != nil {
		return err
	}
	delete(s.podToPP, string(pod.UID))
	if err := s.removeRegistryEntry(instanceID); err != nil {
		// A stale entry is inert: it can only authorize the deletion of the
		// very instance it names, and that instance is already gone.
		logger.Printf("failed to remove instance %s from the peerpod registry: %v", instanceID, err)
	}
	logger.Printf("%s's owned PeerPod object can now be deleted", podname)
	return nil
}
