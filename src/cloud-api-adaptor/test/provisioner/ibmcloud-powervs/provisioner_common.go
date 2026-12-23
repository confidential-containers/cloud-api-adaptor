// (C) Copyright Confidential Containers Contributors
// SPDX-License-Identifier: Apache-2.0

package ibmcloudpowervs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/IBM-Cloud/power-go-client/clients/instance"
	"github.com/IBM-Cloud/power-go-client/ibmpisession"
	"github.com/IBM-Cloud/power-go-client/power/client/p_cloud_networks"
	"github.com/IBM-Cloud/power-go-client/power/models"
	"github.com/IBM/go-sdk-core/v5/core"
	log "github.com/sirupsen/logrus"
	"sigs.k8s.io/e2e-framework/pkg/envconf"

	pv "github.com/confidential-containers/cloud-api-adaptor/src/cloud-api-adaptor/test/provisioner"
	kindutils "github.com/confidential-containers/cloud-api-adaptor/src/cloud-api-adaptor/test/provisioner/common/kind"
)

const (
	instanceDeleteTimeout      = 10 * time.Minute
	instanceDeletePollInterval = 10 * time.Second
	networkDeleteTimeout       = 15 * time.Minute
	networkDeletePollInterval  = 15 * time.Second
)

// IBMCloudPowerVSProvisioner implements CloudProvisioner for IBM Cloud PowerVS.
type IBMCloudPowerVSProvisioner struct {
	kind *kindutils.KindCluster

	IBMCloudPowerVSAPIKey    string
	IBMCloudAccountID        string
	PowerVSZone              string
	PowerVSServiceInstanceID string
	PowerVSImageID           string
	PowerVSNetworkID         string
	PowerVSSSHKeyName        string
	PowerVSSystemType        string
	PowerVSMemory            string
	PowerVSProcessorType     string
	PowerVSProcessors        string
	ForwarderPort            string
	ProxyTimeout             string
	UsePublicIP              string
	publicNetworkID          string
}

func (p *IBMCloudPowerVSProvisioner) CreateCluster(ctx context.Context, cfg *envconf.Config) error {
	log.Infof("IBMCloudPowerVS: checking podvm image %s exists and is active", p.PowerVSImageID)
	if err := p.CheckImageExistsAndActive(ctx); err != nil {
		return fmt.Errorf("podvm image check failed: %w", err)
	}
	log.Infof("IBMCloudPowerVS: podvm image %s is active", p.PowerVSImageID)

	log.Info("IBMCloudPowerVS: provisioning local kind cluster for e2e tests")
	if err := p.kind.CreateCluster(ctx, cfg); err != nil {
		return err
	}
	log.Info("IBMCloudPowerVS: kind cluster ready")
	return nil
}

func (p *IBMCloudPowerVSProvisioner) DeleteCluster(ctx context.Context, cfg *envconf.Config) error {
	log.Info("IBMCloudPowerVS: deleting local kind cluster")
	if err := p.kind.DeleteCluster(ctx, cfg); err != nil {
		return err
	}
	log.Info("IBMCloudPowerVS: kind cluster deleted")
	return nil
}

func (p *IBMCloudPowerVSProvisioner) CreateVPC(ctx context.Context, cfg *envconf.Config) error {
	if !strings.EqualFold(p.UsePublicIP, "true") {
		return nil
	}

	client, err := newPowerVSNetworkClient(ctx, p.IBMCloudPowerVSAPIKey, p.IBMCloudAccountID, p.PowerVSServiceInstanceID, p.PowerVSZone)
	if err != nil {
		return fmt.Errorf("failed to create PowerVS network client: %w", err)
	}

	name := fmt.Sprintf("caa-e2e-public-%d", time.Now().Unix())
	log.Infof("IBMCloudPowerVS: creating public network %s", name)
	network, err := client.Create(&models.NetworkCreate{
		Name: name,
		Type: core.StringPtr("pub-vlan"),
	})
	if err != nil {
		return fmt.Errorf("failed to create public network %s: %w", name, err)
	}
	if network.NetworkID == nil {
		return fmt.Errorf("public network %s was created without a network ID", name)
	}

	p.publicNetworkID = *network.NetworkID
	p.PowerVSNetworkID = p.publicNetworkID
	log.Infof("IBMCloudPowerVS: public network %s created with ID %s", name, p.publicNetworkID)
	return nil
}

func (p *IBMCloudPowerVSProvisioner) DeleteVPC(ctx context.Context, cfg *envconf.Config) error {
	if p.publicNetworkID == "" {
		return nil
	}

	session, err := newPowerVSSession(p.IBMCloudPowerVSAPIKey, p.IBMCloudAccountID, p.PowerVSZone)
	if err != nil {
		return fmt.Errorf("failed to create PowerVS session: %w", err)
	}
	instanceClient := instance.NewIBMPIInstanceClient(ctx, session, p.PowerVSServiceInstanceID)
	networkClient := instance.NewIBMPINetworkClient(ctx, session, p.PowerVSServiceInstanceID)

	if err := deleteInstancesOnNetwork(ctx, instanceClient, p.publicNetworkID); err != nil {
		return err
	}

	if err := deleteNetworkWhenFree(ctx, networkClient, p.publicNetworkID); err != nil {
		return err
	}
	p.publicNetworkID = ""
	log.Info("IBMCloudPowerVS: public network deleted")
	return nil
}

func deleteNetworkWhenFree(ctx context.Context, client *instance.IBMPINetworkClient, networkID string) error {
	ctx, cancel := context.WithTimeout(ctx, networkDeleteTimeout)
	defer cancel()

	for {
		log.Infof("IBMCloudPowerVS: deleting public network %s", networkID)
		err := client.Delete(networkID)
		if err == nil {
			return nil
		}

		var conflict *p_cloud_networks.PcloudNetworksDeleteConflict
		if !errors.As(err, &conflict) {
			return fmt.Errorf("failed to delete public network %s: %w", networkID, err)
		}

		log.Infof("IBMCloudPowerVS: network %s is still in use, retrying in %s: %v", networkID, networkDeletePollInterval, err)
		select {
		case <-ctx.Done():
			return fmt.Errorf("network %s still in use after %s: %w", networkID, networkDeleteTimeout, err)
		case <-time.After(networkDeletePollInterval):
		}
	}
}

func deleteInstancesOnNetwork(ctx context.Context, client *instance.IBMPIInstanceClient, networkID string) error {
	ctx, cancel := context.WithTimeout(ctx, instanceDeleteTimeout)
	defer cancel()

	deleteRequested := map[string]bool{}
	for {
		remaining, err := listInstancesOnNetwork(client, networkID)
		if err != nil {
			return err
		}
		if len(remaining) == 0 {
			return nil
		}

		for id, name := range remaining {
			if deleteRequested[id] {
				continue
			}
			log.Infof("IBMCloudPowerVS: deleting instance %s (%s) on network %s", name, id, networkID)
			if err := client.Delete(id); err != nil {
				return fmt.Errorf("failed to delete instance %s (%s): %w", name, id, err)
			}
			deleteRequested[id] = true
		}

		log.Infof("IBMCloudPowerVS: waiting for %d instance(s) on network %s to be deleted", len(remaining), networkID)
		select {
		case <-ctx.Done():
			log.Warnf("IBMCloudPowerVS: %d instance(s) still on network %s after %s, proceeding to delete the network", len(remaining), networkID, instanceDeleteTimeout)
			return nil
		case <-time.After(instanceDeletePollInterval):
		}
	}
}

func listInstancesOnNetwork(client *instance.IBMPIInstanceClient, networkID string) (map[string]string, error) {
	all, err := client.GetAll()
	if err != nil {
		return nil, fmt.Errorf("failed to list instances: %w", err)
	}

	found := map[string]string{}
	for _, ins := range all.PvmInstances {
		if ins == nil || ins.PvmInstanceID == nil {
			continue
		}
		for _, n := range ins.Networks {
			if n != nil && n.NetworkID == networkID {
				name := ""
				if ins.ServerName != nil {
					name = *ins.ServerName
				}
				found[*ins.PvmInstanceID] = name
				break
			}
		}
	}
	return found, nil
}

func (p *IBMCloudPowerVSProvisioner) GetProperties(ctx context.Context, cfg *envconf.Config) map[string]string {
	return map[string]string{
		"IBMCLOUD_API_KEY":            p.IBMCloudPowerVSAPIKey,
		"IBMCLOUD_ACCOUNT_ID":         p.IBMCloudAccountID,
		"POWERVS_ZONE":                p.PowerVSZone,
		"POWERVS_SERVICE_INSTANCE_ID": p.PowerVSServiceInstanceID,
		"POWERVS_IMAGE_ID":            p.PowerVSImageID,
		"POWERVS_NETWORK_ID":          p.PowerVSNetworkID,
		"POWERVS_SSH_KEY_NAME":        p.PowerVSSSHKeyName,
		"POWERVS_SYSTEM_TYPE":         p.PowerVSSystemType,
		"POWERVS_MEMORY":              p.PowerVSMemory,
		"POWERVS_PROCESSOR_TYPE":      p.PowerVSProcessorType,
		"POWERVS_PROCESSORS":          p.PowerVSProcessors,
		"FORWARDER_PORT":              p.ForwarderPort,
		"PROXY_TIMEOUT":               p.ProxyTimeout,
		"USE_PUBLIC_IP":               p.UsePublicIP,
	}
}

func (p *IBMCloudPowerVSProvisioner) UploadPodvm(imagePath string, ctx context.Context, cfg *envconf.Config) error {
	return nil
}

func NewIBMCloudPowerVSProvisioner(properties map[string]string) (pv.CloudProvisioner, error) {
	provisioner, err := newIBMCloudPowerVSProvisioner(properties)
	if err != nil {
		return nil, err
	}

	provisioner.kind, err = kindutils.NewKindCluster(properties)
	if err != nil {
		return nil, err
	}

	return provisioner, nil
}

func (p *IBMCloudPowerVSProvisioner) CheckImageExistsAndActive(ctx context.Context) error {
	if p.PowerVSImageID == "" {
		return fmt.Errorf("POWERVS_IMAGE_ID is not set")
	}

	client, err := newPowerVSImageClient(ctx, p.IBMCloudPowerVSAPIKey, p.IBMCloudAccountID, p.PowerVSServiceInstanceID, p.PowerVSZone)
	if err != nil {
		return fmt.Errorf("failed to create PowerVS client: %w", err)
	}

	image, err := client.Get(p.PowerVSImageID)
	if err != nil {
		return fmt.Errorf("failed to get image with ID %s: %w", p.PowerVSImageID, err)
	}
	if image == nil {
		return fmt.Errorf("image with ID %s was not found", p.PowerVSImageID)
	}

	if image.State != "active" {
		return fmt.Errorf("image with ID %s is not active (current state: %q)", p.PowerVSImageID, image.State)
	}

	return nil
}

func newPowerVSImageClient(ctx context.Context, apiKey, accountID, serviceInstanceID, zone string) (*instance.IBMPIImageClient, error) {
	authenticator := &core.IamAuthenticator{
		ApiKey: apiKey,
	}

	session, err := ibmpisession.NewIBMPISession(&ibmpisession.IBMPIOptions{
		Authenticator: authenticator,
		UserAccount:   accountID,
		Zone:          zone,
	})
	if err != nil {
		return nil, err
	}

	return instance.NewIBMPIImageClient(ctx, session, serviceInstanceID), nil
}

func newPowerVSSession(apiKey, accountID, zone string) (*ibmpisession.IBMPISession, error) {
	return ibmpisession.NewIBMPISession(&ibmpisession.IBMPIOptions{
		Authenticator: &core.IamAuthenticator{
			ApiKey: apiKey,
		},
		UserAccount: accountID,
		Zone:        zone,
	})
}

func newPowerVSNetworkClient(ctx context.Context, apiKey, accountID, serviceInstanceID, zone string) (*instance.IBMPINetworkClient, error) {
	session, err := newPowerVSSession(apiKey, accountID, zone)
	if err != nil {
		return nil, err
	}

	return instance.NewIBMPINetworkClient(ctx, session, serviceInstanceID), nil
}
