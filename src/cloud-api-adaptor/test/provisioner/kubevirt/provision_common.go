// (C) Copyright Confidential Containers Contributors
// SPDX-License-Identifier: Apache-2.0

package kubevirt

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	pv "github.com/confidential-containers/cloud-api-adaptor/src/cloud-api-adaptor/test/provisioner"
	"kubevirt.io/client-go/kubecli"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

var KubeVirtProvs = &KubeVirtProvisioner{}

type Virtclient struct {
	client kubecli.KubevirtClient
}

type KubeVirtProvisioner struct {
	kubevirtClient *Virtclient
	Properties     map[string]string
	CaaImage       string
	PluginImage    string
}

func expandUser(filePath string) (expandedPath string, err error) {
	if strings.HasPrefix(filePath, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, filePath[2:]), nil
	}
	return filePath, nil
}

// NewKubeVirtProvisioner creates a new instance of KubeVirtProvisioner with the provided properties.
func newKubeVirtClient(kubeconfigPath string) (*Virtclient, error) {

	if kubeconfigPath == "" {
		return nil, fmt.Errorf("path_to_kubeconfig is not set")
	}

	virtClient, err := kubecli.GetKubevirtClientFromFlags("", kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create KubeVirt client: %v", err)
	}

	return &Virtclient{client: virtClient}, nil
}

func NewKubeVirtProvisioner(properties map[string]string) (pv.CloudProvisioner, error) {

	for k, v := range properties {
		if strings.HasSuffix(k, "CONFIG_PATH") {
			expandedPath, err := expandUser(v)
			if err != nil {
				return nil, fmt.Errorf("failed to expand path for %s: %v", k, err)
			}
			properties[k] = expandedPath
		}
	}

	client, err := newKubeVirtClient(properties["KUBEVIRT_KUBECONFIG_PATH"])
	if err != nil {
		return nil, err
	}

	println("Properties received by NewKubeVirtProvisioner:")
	props := make(map[string]string)
	for k, v := range properties {
		if strings.HasPrefix(k, "KUBEVIRT_") {
			props[k] = v
			println(k, "=", v)
		}
	}

	KubeVirtProvs = &KubeVirtProvisioner{
		kubevirtClient: client,
		Properties:     props,
		CaaImage:       properties["CAA_IMAGE"],
		PluginImage:    properties["PLUGIN_IMAGE"],
	}
	return KubeVirtProvs, nil
}

func (p *KubeVirtProvisioner) KubevirtClient() kubecli.KubevirtClient {
	if p == nil || p.kubevirtClient == nil {
		return nil
	}
	return p.kubevirtClient.client
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}

	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	dstFile, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	if _, err = io.Copy(dstFile, srcFile); err != nil {
		return err
	}

	return dstFile.Sync()
}

func (p *KubeVirtProvisioner) CreateCluster(ctx context.Context, cfg *envconf.Config) error {
	return nil
}

func (p *KubeVirtProvisioner) CreateVPC(ctx context.Context, cfg *envconf.Config) error {
	return nil
}

func (p *KubeVirtProvisioner) DeleteCluster(ctx context.Context, cfg *envconf.Config) error {
	return nil
}

func (p *KubeVirtProvisioner) DeleteVPC(ctx context.Context, cfg *envconf.Config) error {
	return nil
}

func (p *KubeVirtProvisioner) GetProperties(ctx context.Context, cfg *envconf.Config) map[string]string {
	props := make(map[string]string)
	props["CAA_IMAGE"] = p.CaaImage
	props["PLUGIN_IMAGE"] = p.PluginImage

	for k, v := range p.Properties {
		props[k] = v
	}
	return props
}

func (p *KubeVirtProvisioner) UploadPodvm(imagePath string, ctx context.Context, cfg *envconf.Config) error {
	return nil
}

type KubeVirtInstallChart struct {
	Helm       *pv.Helm
	installDir string
}

func NewKubeVirtInstallChart(installDir, provider string) (pv.InstallChart, error) {
	chartPath := filepath.Join(installDir, "charts", "peerpods")
	namespace := pv.GetCAANamespace()
	releaseName := "peerpods"
	debug := false

	helm, err := pv.NewHelm(chartPath, namespace, releaseName, provider, debug)
	if err != nil {
		return nil, err
	}

	return &KubeVirtInstallChart{
		Helm:       helm,
		installDir: installDir,
	}, nil
}

func (o *KubeVirtInstallChart) GetHelm() *pv.Helm { return o.Helm }

func (o *KubeVirtInstallChart) Install(ctx context.Context, cfg *envconf.Config) error {
	return o.Helm.Install(ctx, cfg)
}

func (o *KubeVirtInstallChart) Uninstall(ctx context.Context, cfg *envconf.Config) error {
	return o.Helm.Uninstall(ctx, cfg)
}

func (o *KubeVirtInstallChart) Configure(ctx context.Context, cfg *envconf.Config, properties map[string]string) error {
	if KubeVirtProvs.CaaImage != "" {
		// Split the CAA image into name and tag using the last colon as the separator
		lastColonIndex := strings.LastIndex(KubeVirtProvs.CaaImage, ":")

		if lastColonIndex == -1 || lastColonIndex == 0 || lastColonIndex >= len(KubeVirtProvs.CaaImage)-1 {
			return fmt.Errorf("invalid CAA image format: %s", KubeVirtProvs.CaaImage)
		}

		o.Helm.OverrideValues["image.name"] = KubeVirtProvs.CaaImage[:lastColonIndex]
		o.Helm.OverrideValues["image.tag"] = KubeVirtProvs.CaaImage[lastColonIndex+1:]
	}

	if KubeVirtProvs.PluginImage != "" {

		// Split the Plugin image into name and tag using the last colon as the separator
		lastColonIndex := strings.LastIndex(KubeVirtProvs.PluginImage, ":")

		if lastColonIndex == -1 || lastColonIndex == 0 || lastColonIndex >= len(KubeVirtProvs.PluginImage)-1 {
			return fmt.Errorf("invalid Plugin image format: %s", KubeVirtProvs.PluginImage)
		}
		o.Helm.OverrideValues["pluginimage.name"] = KubeVirtProvs.PluginImage[:lastColonIndex]
		o.Helm.OverrideValues["pluginimage.tag"] = KubeVirtProvs.PluginImage[lastColonIndex+1:]

		o.Helm.OverrideProviderValues["CLOUD_PROVIDER_EXTERNAL_PLUGIN_HASH"] = KubeVirtProvs.Properties["KUBEVIRT_PLUGIN_HASH"]
		o.Helm.OverrideProviderValues["CLOUD_PROVIDER_EXTERNAL_PLUGIN_PATH"] = KubeVirtProvs.Properties["KUBEVIRT_PLUGIN_PATH"]
		o.Helm.OverrideProviderValues["ENABLE_CLOUD_PROVIDER_EXTERNAL_PLUGIN"] = KubeVirtProvs.Properties["KUBEVIRT_ENABLE_PLUGIN"]
	}

	// Override provider values
	// for k, v := range properties {
	// 	if v != "" {
	// 		o.Helm.OverrideProviderValues[k] = v
	// 	}
	// }

	// Copy config files to the helm chart directory
	dstDir := filepath.Join(o.installDir, "charts", "peerpods", "providers", "kubevirt")
	if _, err := os.Stat(dstDir); err != nil {
		if os.IsNotExist(err) {
			if err = os.MkdirAll(dstDir, 0o755); err != nil {
				return fmt.Errorf("failed to create directory %s: %w", dstDir, err)
			}
		} else {
			return fmt.Errorf("failed to stat directory %s: %w", dstDir, err)
		}
	}

	paths := map[string]bool{
		"KUBEVIRT_KUBECONFIG_PATH":    true,
		"KUBEVIRT_VMCONFIG_PATH":      true,
		"KUBEVIRT_SERVICECONFIG_PATH": false,
	}

	for k, required := range paths {
		srcPath := properties[k]
		if srcPath == "" {
			if required {
				return fmt.Errorf("%s is not set in properties", k)
			}
			continue
		}
		if err := copyFile(srcPath, filepath.Join(dstDir, filepath.Base(srcPath))); err != nil {
			return fmt.Errorf("failed to copy %s from %s to %s: %w", k, srcPath, dstDir, err)
		}
	}

	return nil
}
