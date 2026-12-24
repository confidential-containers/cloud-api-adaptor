package azure

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	armcontainerservice "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v4"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi"
	armnetwork "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v2"

	pv "github.com/confidential-containers/cloud-api-adaptor/src/cloud-api-adaptor/test/provisioner"
	"github.com/confidential-containers/cloud-api-adaptor/src/cloud-providers/util"
)

type cleanupTransport func(*http.Request) (*http.Response, error)

func (f cleanupTransport) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

type cleanupCredential struct{}

func (cleanupCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "test-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func TestAzureCleanup(t *testing.T) {
	for _, tc := range []struct {
		name           string
		podVMs         bool
		identityStatus int
		clusterStatus  int
		wantStatus     int
	}{
		{name: "PodVM cleanup after cluster deletion", podVMs: true, clusterStatus: http.StatusNotFound},
		{name: "PodVM lookup forbidden", podVMs: true, clusterStatus: http.StatusForbidden, wantStatus: http.StatusForbidden},
		{name: "PodVM lookup server error", podVMs: true, clusterStatus: http.StatusInternalServerError, wantStatus: http.StatusInternalServerError},
		{name: "cluster deletion", identityStatus: http.StatusNoContent, clusterStatus: http.StatusNoContent},
		{name: "cluster already deleted", identityStatus: http.StatusNoContent, clusterStatus: http.StatusNotFound},
		{name: "identity and cluster already deleted", identityStatus: http.StatusNotFound, clusterStatus: http.StatusNotFound},
		{name: "identity already deleted", identityStatus: http.StatusNotFound, clusterStatus: http.StatusNoContent},
		{name: "identity deletion forbidden", identityStatus: http.StatusForbidden, wantStatus: http.StatusForbidden},
		{name: "cluster deletion forbidden", identityStatus: http.StatusNoContent, clusterStatus: http.StatusForbidden, wantStatus: http.StatusForbidden},
		{name: "cluster deletion server error", identityStatus: http.StatusNoContent, clusterStatus: http.StatusInternalServerError, wantStatus: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := AzureProps
			t.Cleanup(func() { AzureProps = original })

			var requests []string
			options := &arm.ClientOptions{
				ClientOptions: azcore.ClientOptions{
					Retry: policy.RetryOptions{MaxRetries: -1},
					Transport: cleanupTransport(func(req *http.Request) (*http.Response, error) {
						status := tc.clusterStatus
						resource := "cluster"
						method := http.MethodDelete
						if strings.Contains(req.URL.Path, "/federatedIdentityCredentials/") {
							resource = "identity"
							status = tc.identityStatus
						} else if tc.podVMs {
							method = http.MethodGet
						}
						requests = append(requests, resource)
						if req.Method != method || status == 0 {
							t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
						}
						return &http.Response{
							StatusCode: status,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"error":{"code":"TestError","message":"HTTP %d"}}`, status))),
							Request:    req,
						}, nil
					}),
				},
			}
			aks, err := armcontainerservice.NewManagedClustersClient("subscription", cleanupCredential{}, options)
			if err != nil {
				t.Fatal(err)
			}
			identity, err := armmsi.NewFederatedIdentityCredentialsClient("subscription", cleanupCredential{}, options)
			if err != nil {
				t.Fatal(err)
			}
			AzureProps = &AzureProperties{
				ResourceGroupName:                  "resource-group",
				ClusterName:                        "cluster",
				ManagedIdentityName:                "identity",
				FederatedCredentialName:            "credential",
				ManagedAksClient:                   aks,
				FederatedIdentityCredentialsClient: identity,
			}
			p := &AzureCloudProvisioner{}
			if tc.podVMs {
				err = p.DeletePodVMInstance(context.Background(), nil)
			} else {
				err = p.DeleteCluster(context.Background(), nil)
			}
			if tc.wantStatus == 0 {
				if err != nil {
					t.Fatalf("cleanup failed: %v", err)
				}
			} else {
				var responseErr *azcore.ResponseError
				if !errors.As(err, &responseErr) || responseErr.StatusCode != tc.wantStatus {
					t.Fatalf("expected HTTP %d error, got %v", tc.wantStatus, err)
				}
			}
			wantRequests := "identity,cluster"
			if tc.podVMs {
				wantRequests = "cluster"
			} else if tc.identityStatus == http.StatusForbidden {
				wantRequests = "identity"
			}
			if got := strings.Join(requests, ","); got != wantRequests {
				t.Errorf("cleanup requests = %q, want %q", got, wantRequests)
			}
		})
	}
}

// Pod VM cleanup on deprovisioning is only invoked if the provisioner satisfies
// this interface, and is silently skipped otherwise.
func TestAzureProvisionerImplementsPodVMInstanceHandler(t *testing.T) {
	var p pv.CloudProvisioner = &AzureCloudProvisioner{}
	if _, ok := p.(pv.PodVMInstanceHandler); !ok {
		t.Fatal("AzureCloudProvisioner does not satisfy pv.PodVMInstanceHandler, pod VM cleanup would be silently skipped")
	}
}

// Pod VMs are identified by their name prefix when cleaning them up. If the
// naming scheme changes, they would no longer be recognised and would leak.
func TestPodVMNamePrefixMatchesGeneratedNames(t *testing.T) {
	name := util.GenerateInstanceName("nginx-caa-5bddddbf56-7kfvf", "4ef7f83bbef5404d0db7915191b739ef535d97a17659a87851f3d33a4da3a936", 63)
	if !strings.HasPrefix(name, podVMNamePrefix) {
		t.Errorf("generated instance name %q does not start with %q", name, podVMNamePrefix)
	}
}

func sn(name, prefix string) *armnetwork.Subnet {
	return &armnetwork.Subnet{
		Name:       to.Ptr(name),
		Properties: &armnetwork.SubnetPropertiesFormat{AddressPrefix: to.Ptr(prefix)},
	}
}

func TestPeerPodPrefix(t *testing.T) {
	for _, tc := range []struct {
		name    string
		subnets []*armnetwork.Subnet
		want    string
	}{
		{"docs example", []*armnetwork.Subnet{sn("aks-subnet", "10.224.0.0/16")}, "10.225.0.0/16"},
		{"skips occupied", []*armnetwork.Subnet{sn("aks-subnet", "10.224.0.0/16"), sn("other", "10.225.0.0/16")}, "10.226.0.0/16"},
		{"smaller mask", []*armnetwork.Subnet{sn("aks-subnet", "10.224.0.0/24")}, "10.224.1.0/24"},
		{"idempotent reuse", []*armnetwork.Subnet{sn("aks-subnet", "10.224.0.0/16"), sn("peerpod", "10.225.0.0/16")}, "10.225.0.0/16"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := peerPodPrefix(tc.subnets)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != netip.MustParsePrefix(tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPeerPodPrefixErrors(t *testing.T) {
	if _, err := peerPodPrefix(nil); err == nil {
		t.Error("expected error for empty subnet list")
	}
	if _, err := peerPodPrefix([]*armnetwork.Subnet{sn("v6", "fd00::/64")}); err == nil {
		t.Error("expected error for IPv6 prefix")
	}
}
