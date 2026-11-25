//go:build libvirt && cgo

// (C) Copyright Confidential Containers Contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"os"
	"os/exec"
	"path"
	"path/filepath"

	pv "github.com/confidential-containers/cloud-api-adaptor/src/cloud-api-adaptor/test/provisioner"
	log "github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"libvirt.org/go/libvirt"
	"libvirt.org/go/libvirtxml"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

const AlternateVolumeName = "another-podvm-base.qcow2"
const DefaultMemory = 8192
const DefaultCPU = 2

// LibvirtProvisioner implements the CloudProvisioner interface for Libvirt.
type LibvirtProvisioner struct {
	caaImage         string           // The CAA image to install
	conn             *libvirt.Connect // Libvirt connection
	containerRuntime string           // Name of the container runtime
	network          string           // Network name
	sshKeyFile       string           // SSH key file used to connect to Libvirt
	storage          string           // Storage pool name
	uri              string           // Libvirt URI
	wd               string           // libvirt's directory path on this repository
	volumeName       string           // Podvm volume name
	clusterName      string           // Cluster name
	tunnelType       string           // Tunnel Type
	vxlanPort        string           // VXLAN port number
	initdata         string           // InitData
	createdVolumes   []string         // Podvm volumes created by CreateVPC
}

type LibvirtInstallChart struct {
	Helm *pv.Helm
}

func NewLibvirtProvisioner(properties map[string]string) (pv.CloudProvisioner, error) {
	wd, err := filepath.Abs(path.Join("..", "..", "libvirt"))
	if err != nil {
		return nil, err
	}
	network := "default"
	if properties["libvirt_network"] != "" {
		network = properties["libvirt_network"]
	}

	sshKeyFile := ""
	if properties["libvirt_ssh_key_file"] != "" {
		sshKeyFile = properties["libvirt_ssh_key_file"]
	}

	storage := "default"
	if properties["libvirt_storage"] != "" {
		storage = properties["libvirt_storage"]
	}

	uri := "qemu+ssh://root@192.168.122.1/system?no_verify=1"
	if properties["libvirt_uri"] != "" {
		uri = properties["libvirt_uri"]
	}

	volumeName := "podvm-base.qcow2"
	if properties["libvirt_vol_name"] != "" {
		volumeName = properties["libvirt_vol_name"]
	}

	connURI := "qemu:///system"
	if properties["libvirt_conn_uri"] != "" {
		connURI = properties["libvirt_conn_uri"]
	}
	conn, err := libvirt.NewConnect(connURI)
	if err != nil {
		return nil, err
	}

	clusterName := "peer-pods"
	if properties["cluster_name"] != "" {
		clusterName = properties["cluster_name"]
	}

	tunnelType := ""
	if properties["tunnel_type"] != "" {
		tunnelType = properties["tunnel_type"]
	}

	vxlanPort := ""
	if properties["vxlan_port"] != "" {
		vxlanPort = properties["vxlan_port"]
	}

	initdata := ""
	if properties["INITDATA"] != "" {
		initdata = properties["INITDATA"]
	}

	// TODO: Check network and storage are not nil?
	return &LibvirtProvisioner{
		caaImage:         properties["CAA_IMAGE"],
		conn:             conn,
		containerRuntime: properties["container_runtime"],
		network:          network,
		sshKeyFile:       sshKeyFile,
		storage:          storage,
		uri:              uri,
		wd:               wd,
		volumeName:       volumeName,
		clusterName:      clusterName,
		tunnelType:       tunnelType,
		vxlanPort:        vxlanPort,
		initdata:         initdata,
	}, nil
}

func (l *LibvirtProvisioner) CreateCluster(ctx context.Context, cfg *envconf.Config) error {

	cmd := exec.Command("/bin/bash", "-c", "./kcli_cluster.sh create")
	cmd.Dir = l.wd
	cmd.Stdout = os.Stdout
	// TODO: better handle stderr. Messages getting out of order.
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env, "CLUSTER_NAME="+l.clusterName)
	cmd.Env = append(cmd.Env, "LIBVIRT_NETWORK="+l.network)
	cmd.Env = append(cmd.Env, "LIBVIRT_POOL="+l.storage)
	err := cmd.Run()
	if err != nil {
		return err
	}

	clusterName := l.clusterName
	home, _ := os.UserHomeDir()
	kubeconfig := path.Join(home, ".kcli/clusters", clusterName, "auth/kubeconfig")
	cfg.WithKubeconfigFile(kubeconfig)

	if err := pv.AddNodeRoleWorkerLabel(ctx, clusterName, cfg); err != nil {

		return fmt.Errorf("labeling nodes: %w", err)
	}

	return nil
}

func (l *LibvirtProvisioner) CreateVPC(ctx context.Context, cfg *envconf.Config) error {
	// TODO: create a temporary Network and storage pool to use on
	// the tests.
	net, err := l.conn.LookupNetworkByName(l.network)
	if err != nil {
		return fmt.Errorf("network '%s' not found. It should be created beforehand", l.network)
	}
	_ = net.Free()

	sPool, err := l.conn.LookupStoragePoolByName(l.storage)
	if err != nil {
		return fmt.Errorf("storage pool '%s' not found. It should be created beforehand", l.storage)
	}
	defer func() { _ = sPool.Free() }()

	// Create two volumes to test the multiple podvm image scenario.
	lVolumes := [2]string{l.volumeName, AlternateVolumeName}

	// Create the podvm storage volumes if it does not exist.
	for _, volume := range lVolumes {
		sVol, err := sPool.LookupStorageVolByName(volume)
		if err == nil {
			_ = sVol.Free()
			continue
		}
		volCfg := libvirtxml.StorageVolume{
			Name: volume,
			Capacity: &libvirtxml.StorageVolumeSize{
				Unit:  "GiB",
				Value: 20,
			},
			Allocation: &libvirtxml.StorageVolumeSize{
				Unit:  "GiB",
				Value: 2,
			},
			Target: &libvirtxml.StorageVolumeTarget{
				Format: &libvirtxml.StorageVolumeTargetFormat{
					Type: "qcow2",
				},
			},
		}
		xml, err := volCfg.Marshal()
		if err != nil {
			return err
		}
		newVol, err := sPool.StorageVolCreateXML(xml, libvirt.STORAGE_VOL_CREATE_PREALLOC_METADATA)
		if err != nil {
			return err
		}
		_ = newVol.Free()
		l.createdVolumes = append(l.createdVolumes, volume)
	}
	return nil
}

func (l *LibvirtProvisioner) DeleteCluster(ctx context.Context, cfg *envconf.Config) error {
	cmd := exec.Command("/bin/bash", "-c", "./kcli_cluster.sh delete")
	cmd.Dir = l.wd
	cmd.Stdout = os.Stdout
	// TODO: better handle stderr. Messages getting out of order.
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil {
		return err
	}

	return nil
}

// DeleteVPC deletes the podvm storage volumes that CreateVPC created.
//
// NOTE: the volumes are tracked in memory (createdVolumes), so this only
// cleans up volumes created by the same LibvirtProvisioner instance. A
// separate process, such as `provisioner-cli -action=deprovision` run after
// an earlier `-action=provision`, starts with an empty list and deletes
// nothing. Supporting that would require persisting which volumes
// CreateVPC created (for example in a state file) and reloading it here.
func (l *LibvirtProvisioner) DeleteVPC(ctx context.Context, cfg *envconf.Config) error {
	if len(l.createdVolumes) == 0 {
		return nil
	}

	sPool, err := l.conn.LookupStoragePoolByName(l.storage)
	if err != nil {
		return fmt.Errorf("storage pool '%s' not found: %w", l.storage, err)
	}
	defer func() { _ = sPool.Free() }()

	// Only delete the volumes created by CreateVPC, so that pre-existing
	// volumes are left untouched. Volumes that could not be deleted are kept
	// in the list so that a later call can retry them.
	var remaining []string
	var errs []error
	for _, volume := range l.createdVolumes {
		sVol, err := sPool.LookupStorageVolByName(volume)
		if err != nil {
			// A volume that no longer exists has already been cleaned up.
			if !errors.Is(err, libvirt.ERR_NO_STORAGE_VOL) {
				remaining = append(remaining, volume)
				errs = append(errs, fmt.Errorf("failed to look up storage volume '%s': %w", volume, err))
			}
			continue
		}
		if err := sVol.Delete(0); err != nil {
			remaining = append(remaining, volume)
			errs = append(errs, fmt.Errorf("failed to delete storage volume '%s': %w", volume, err))
		}
		_ = sVol.Free()
	}
	l.createdVolumes = remaining
	return errors.Join(errs...)
}

func (l *LibvirtProvisioner) GetProperties(ctx context.Context, cfg *envconf.Config) map[string]string {
	return map[string]string{
		"CAA_IMAGE":         l.caaImage,
		"CONTAINER_RUNTIME": l.containerRuntime,
		"network":           l.network,
		"podvm_volume":      l.volumeName,
		"ssh_key_file":      l.sshKeyFile,
		"storage":           l.storage,
		"uri":               l.uri,
		"tunnel_type":       l.tunnelType,
		"vxlan_port":        l.vxlanPort,
		"INITDATA":          l.initdata,
	}
}

func (l *LibvirtProvisioner) UploadPodvm(imagePath string, ctx context.Context, cfg *envconf.Config) error {
	log.Trace("UploadPodvm()")

	sPool, err := l.GetStoragePool()
	if err != nil {
		return err
	}
	defer func() { _ = sPool.Free() }()

	image, err := os.ReadFile(imagePath)
	if err != nil {
		return err
	}

	lVolumes := [2]string{l.volumeName, AlternateVolumeName}

	for _, volume := range lVolumes {
		sVol, err := sPool.LookupStorageVolByName(volume)
		if err != nil {
			return err
		}

		if err := l.uploadToVolume(sVol, image); err != nil {
			return err
		}
	}

	return nil
}

// uploadToVolume streams image into sVol and frees sVol when done.
func (l *LibvirtProvisioner) uploadToVolume(sVol *libvirt.StorageVol, image []byte) error {
	defer func() { _ = sVol.Free() }()

	stream, err := l.conn.NewStream(0)
	if err != nil {
		return err
	}
	defer func() { _ = stream.Free() }()

	if err := sVol.Upload(stream, 0, uint64(len(image)), libvirt.STORAGE_VOL_UPLOAD_SPARSE_STREAM); err != nil {
		_ = stream.Abort()
		return err
	}

	sent := 0
	source := func(_ *libvirt.Stream, nbytes int) ([]byte, error) {
		n := min(nbytes, len(image)-sent)
		chunk := image[sent : sent+n]
		sent += n
		return chunk, nil
	}

	if err := stream.SendAll(source); err != nil {
		_ = stream.Abort()
		return err
	}

	return stream.Finish()
}

func (l *LibvirtProvisioner) GetStoragePool() (*libvirt.StoragePool, error) {
	sp, err := l.conn.LookupStoragePoolByName(l.storage)
	if err != nil {
		return nil, fmt.Errorf("storage pool '%s' not found. It should be created beforehand", l.storage)
	}

	return sp, nil
}

func NewLibvirtInstallChart(installDir, provider string) (pv.InstallChart, error) {
	chartPath := filepath.Join(installDir, "charts", "peerpods")
	namespace := pv.GetCAANamespace()
	releaseName := "peerpods"
	debug := false

	helm, err := pv.NewHelm(chartPath, namespace, releaseName, provider, debug)
	if err != nil {
		return nil, err
	}

	return &LibvirtInstallChart{
		Helm: helm,
	}, nil
}

func (l *LibvirtInstallChart) GetHelm() *pv.Helm { return l.Helm }

func (l *LibvirtInstallChart) Install(ctx context.Context, cfg *envconf.Config) error {
	return l.Helm.Install(ctx, cfg)
}

func (l *LibvirtInstallChart) Uninstall(ctx context.Context, cfg *envconf.Config) error {
	return l.Helm.Uninstall(ctx, cfg)
}

func (l *LibvirtInstallChart) Configure(ctx context.Context, cfg *envconf.Config, properties map[string]string) error {
	if properties["CAA_IMAGE"] != "" {
		img := strings.Split(properties["CAA_IMAGE"], ":")
		imageNameProp := "image.name"
		log.Printf("Configuring helm: override value (%s=%s)", imageNameProp, img[0])
		l.Helm.OverrideValues[imageNameProp] = img[0]
		if len(img) == 2 {
			imageTagProp := "image.tag"
			l.Helm.OverrideValues[imageTagProp] = img[1]
		}
	}

	if properties["CONTAINER_RUNTIME"] == "crio" {
		prop := "kata-deploy.snapshotter.setup"
		l.Helm.OverrideValues[prop] = ""
	}

	// Mapping the internal properties to Helm chart values.
	mapProps := map[string]string{
		"network":      "LIBVIRT_NET",
		"pause_image":  "PAUSE_IMAGE",
		"podvm_volume": "LIBVIRT_VOL_NAME",
		"storage":      "LIBVIRT_POOL",
		"uri":          "LIBVIRT_URI",
		"tunnel_type":  "TUNNEL_TYPE",
		"vxlan_port":   "VXLAN_PORT",
		"INITDATA":     "INITDATA",
	}

	for k, v := range mapProps {
		if properties[k] != "" {
			l.Helm.OverrideProviderValues[v] = properties[k]
		}
	}

	if properties["ssh_key_file"] != "" {
		// Create the secret from the file created in config_libvirt.sh
		secretFile := properties["ssh_key_file"]
		secretName := "ssh-key-secret"
		if err := l.createSSHKeySecret(ctx, cfg, secretFile, secretName); err != nil {
			return err
		}

		// Set the secret name on the helm override
		l.Helm.OverrideValues["secrets.mode"] = "reference"
		l.Helm.OverrideValues["secrets.existingSshKeySecretName"] = secretName
	}
	return nil
}

// createSSHKeySecret creates the ssh-key-secret for libvirt.
// NOTE: Helm deals with secret properties, but this particular one is outside
// its scope for now. We need to create it manually while our Helm template
// doesn't have a mechanism to properly inject secrets (respecting the backend types).
func (l *LibvirtInstallChart) createSSHKeySecret(ctx context.Context, cfg *envconf.Config, sshKeyPath, secretName string) error {
	if sshKeyPath == "" {
		return nil
	}

	client := cfg.Client()

	// Create namespace first if it doesn't exist
	if err := pv.CreateAndWaitForNamespace(ctx, client, l.Helm.Namespace); err != nil {
		return fmt.Errorf("failed to create Namespace: %w", err)
	}

	keyData, err := os.ReadFile(sshKeyPath)
	if err != nil {
		return fmt.Errorf("failed to read ssh key file %s: %w", sshKeyPath, err)
	}

	if err := upsertSSHKeySecret(ctx, client.Resources(), l.Helm.Namespace, secretName, keyData); err != nil {
		return fmt.Errorf("failed to apply ssh-key-secret: %w", err)
	}

	log.Infof("Applied ssh-key-secret from %s", sshKeyPath)
	return nil
}

// upsertSSHKeySecret creates the ssh key secret, or replaces the data of an
// existing secret with the same name and namespace. It is intentionally not a
// generic upsert: labels, annotations and stringData of an existing secret are
// not preserved or merged.
func upsertSSHKeySecret(ctx context.Context, res *resources.Resources, namespace, name string, keyData []byte) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"id_rsa": keyData,
		},
	}

	err := res.Create(ctx, secret)
	if err == nil {
		return nil
	}
	if !k8serrors.IsAlreadyExists(err) {
		return fmt.Errorf("create: %w", err)
	}

	existing := &corev1.Secret{}
	if err := res.Get(ctx, secret.Name, secret.Namespace, existing); err != nil {
		return fmt.Errorf("get existing: %w", err)
	}
	existing.Data = secret.Data
	if err := res.Update(ctx, existing); err != nil {
		return fmt.Errorf("update existing: %w", err)
	}
	return nil
}
