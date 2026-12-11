//go:build cgo

// (C) Copyright Confidential Containers Contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"time"

	provider "github.com/confidential-containers/cloud-api-adaptor/src/cloud-providers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	libvirt "libvirt.org/go/libvirt"
	libvirtxml "libvirt.org/go/libvirtxml"
)

const (
	testBootDisk     = "/var/lib/libvirt/images/root.qcow2"
	testCiDataISO    = "/var/lib/libvirt/images/cidata.iso"
	testCloudInitISO = "/var/lib/libvirt/images/cloudinit.iso"
	testNetworkName  = "default"
)

var testCfg Config

func init() {
	provider.DefaultToEnv(&testCfg.URI, "LIBVIRT_URI", "") // explicitly no fallback here
	provider.DefaultToEnv(&testCfg.PoolName, "LIBVIRT_POOL", defaultPoolName)
	provider.DefaultToEnv(&testCfg.NetworkName, "LIBVIRT_NET", defaultNetworkName)
	provider.DefaultToEnv(&testCfg.VolName, "LIBVIRT_VOL_NAME", defaultVolName)
}

func checkConfig(t *testing.T) {
	if testCfg.URI == "" {
		t.Skipf("Skipping because LIBVIRT_URI is not configured")
	}
}

func TestLibvirtConnection(t *testing.T) {
	checkConfig(t)

	client, err := NewLibvirtClient(testCfg)
	require.NoError(t, err)
	defer client.connection.Close()

	assert.NotEmpty(t, client.nodeInfo)
	assert.NotEmpty(t, client.caps)
}

func TestGetArchitecture(t *testing.T) {
	checkConfig(t)

	client, err := NewLibvirtClient(testCfg)
	require.NoError(t, err)
	defer client.connection.Close()

	node, err := client.connection.GetNodeInfo()
	require.NoError(t, err)

	arch := node.Model
	if arch == "" {
		t.FailNow()
	}
}

func verifyDomainXML(domXML *libvirtxml.Domain) error {
	arch := domXML.OS.Type.Arch
	if arch != archS390x && arch != archAArch64 {
		return nil
	}
	// verify we have iommu on the disks
	for i, disk := range domXML.Devices.Disks {
		if disk.Target.Bus == "virtio" && disk.Driver.IOMMU != "on" {
			return fmt.Errorf("disk [%d] does not have IOMMU assigned", i)
		}
	}
	// verify we have iommu on the networks
	for i, iface := range domXML.Devices.Interfaces {
		if iface.Model.Type == "virtio" && iface.Driver.IOMMU != "on" {
			return fmt.Errorf("interface [%d] does not have IOMMU assigned", i)
		}
	}
	return nil
}

func createTestDomainConfig(name string, cpu, mem uint, networkName, cidataDisk string) *domainConfig {
	return &domainConfig{
		name:        name,
		cpu:         cpu,
		mem:         mem,
		networkName: networkName,
		bootDisk:    testBootDisk,
		cidataDisk:  cidataDisk,
	}
}

func TestCreateDomainXMLArchitectures(t *testing.T) {
	checkConfig(t)

	client, err := NewLibvirtClient(testCfg)
	require.NoError(t, err)
	defer client.connection.Close()

	tests := []struct {
		name         string
		domainName   string
		cpu          uint
		mem          uint
		cidataDisk   string
		expectedArch string
	}{
		{
			name:         "s390x architecture",
			domainName:   "TestCreateDomainS390x",
			cpu:          2,
			mem:          2,
			cidataDisk:   testCiDataISO,
			expectedArch: archS390x,
		},
		{
			name:         "aarch64 architecture",
			domainName:   "TestCreateDomainAArch64",
			cpu:          2,
			mem:          4,
			cidataDisk:   testCloudInitISO,
			expectedArch: archAArch64,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vm := vmConfig{}

			domainCfg := domainConfig{
				name:        tt.domainName,
				cpu:         tt.cpu,
				mem:         tt.mem,
				networkName: client.networkName,
				bootDisk:    testBootDisk,
				cidataDisk:  tt.cidataDisk,
			}

			domCfg, err := createDomainXML(client, &domainCfg, &vm)
			assert.NoError(t, err)

			arch := domCfg.OS.Type.Arch
			if domCfg.OS.Type.Arch != tt.expectedArch {
				t.Skipf("Skipping because architecture is [%s] and not [%s].", arch, tt.expectedArch)
			}

			// verify the config
			err = verifyDomainXML(domCfg)
			assert.NoError(t, err)
		})
	}
}

func TestGetDeletableDiskPaths(t *testing.T) {
	tests := []struct {
		name     string
		domain   *libvirtxml.Domain
		expected []string
	}{
		{
			name: "extract file-backed disks only",
			domain: &libvirtxml.Domain{
				Devices: &libvirtxml.DomainDeviceList{
					Disks: []libvirtxml.DomainDisk{
						{
							Source: &libvirtxml.DomainDiskSource{
								File: &libvirtxml.DomainDiskSourceFile{File: testBootDisk},
							},
						},
						{
							Source: &libvirtxml.DomainDiskSource{
								File: &libvirtxml.DomainDiskSourceFile{File: testCloudInitISO},
							},
						},
					},
				},
			},
			expected: []string{
				testBootDisk,
				testCloudInitISO,
			},
		},
		{
			name: "skip disks without file source",
			domain: &libvirtxml.Domain{
				Devices: &libvirtxml.DomainDeviceList{
					Disks: []libvirtxml.DomainDisk{
						{
							Source: &libvirtxml.DomainDiskSource{
								File: &libvirtxml.DomainDiskSourceFile{File: testBootDisk},
							},
						},
						{
							Source: &libvirtxml.DomainDiskSource{},
						},
						{},
					},
				},
			},
			expected: []string{
				testBootDisk,
			},
		},
		{
			name:     "nil domain returns nil",
			domain:   nil,
			expected: nil,
		},
		{
			name: "empty disk list returns empty slice",
			domain: &libvirtxml.Domain{
				Devices: &libvirtxml.DomainDeviceList{
					Disks: []libvirtxml.DomainDisk{},
				},
			},
			expected: []string{},
		},
		{
			name: "skip disks with empty file path",
			domain: &libvirtxml.Domain{
				Devices: &libvirtxml.DomainDeviceList{
					Disks: []libvirtxml.DomainDisk{
						{
							Source: &libvirtxml.DomainDiskSource{
								File: &libvirtxml.DomainDiskSourceFile{File: ""},
							},
						},
					},
				},
			},
			expected: []string{},
		},
		{
			name: "skip CSI data disks by serial prefix",
			domain: &libvirtxml.Domain{
				Devices: &libvirtxml.DomainDeviceList{
					Disks: []libvirtxml.DomainDisk{
						{
							Source: &libvirtxml.DomainDiskSource{
								File: &libvirtxml.DomainDiskSourceFile{File: testBootDisk},
							},
							Driver: &libvirtxml.DomainDiskDriver{Type: "qcow2"},
							Target: &libvirtxml.DomainDiskTarget{Dev: "sda", Bus: "sata"},
						},
						{
							Source: &libvirtxml.DomainDiskSource{
								File: &libvirtxml.DomainDiskSourceFile{File: "/data/csi-vol-pvc-123.raw"},
							},
							Driver: &libvirtxml.DomainDiskDriver{Name: "qemu", Type: "raw"},
							Target: &libvirtxml.DomainDiskTarget{Dev: "vdb", Bus: "virtio"},
							Serial: "caa-csi-0",
						},
						{
							Source: &libvirtxml.DomainDiskSource{
								File: &libvirtxml.DomainDiskSourceFile{File: "/data/csi-vol-pvc-456.raw"},
							},
							Driver: &libvirtxml.DomainDiskDriver{Name: "qemu", Type: "raw"},
							Target: &libvirtxml.DomainDiskTarget{Dev: "vdc", Bus: "virtio"},
							Serial: "caa-csi-1",
						},
					},
				},
			},
			expected: []string{testBootDisk},
		},
		{
			name: "s390x cidata stays deletable when CSI disks have serial and IOMMU",
			domain: &libvirtxml.Domain{
				Devices: &libvirtxml.DomainDeviceList{
					Disks: []libvirtxml.DomainDisk{
						{
							Source: &libvirtxml.DomainDiskSource{
								File: &libvirtxml.DomainDiskSourceFile{File: testBootDisk},
							},
							Driver: &libvirtxml.DomainDiskDriver{Name: "qemu", Type: "qcow2", IOMMU: "on"},
							Target: &libvirtxml.DomainDiskTarget{Dev: "vda", Bus: "virtio"},
						},
						{
							Source: &libvirtxml.DomainDiskSource{
								File: &libvirtxml.DomainDiskSourceFile{File: "/var/lib/libvirt/images/cidata.iso"},
							},
							Driver: &libvirtxml.DomainDiskDriver{Name: "qemu", Type: "raw", IOMMU: "on"},
							Target: &libvirtxml.DomainDiskTarget{Dev: "vdb", Bus: "virtio"},
						},
						{
							Source: &libvirtxml.DomainDiskSource{
								File: &libvirtxml.DomainDiskSourceFile{File: "/data/csi-vol-pvc-789.raw"},
							},
							Driver: &libvirtxml.DomainDiskDriver{Name: "qemu", Type: "raw", IOMMU: "on"},
							Target: &libvirtxml.DomainDiskTarget{Dev: "vdc", Bus: "virtio"},
							Serial: "caa-csi-0",
						},
					},
				},
			},
			expected: []string{testBootDisk, "/var/lib/libvirt/images/cidata.iso"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			paths := getDeletableDiskPaths(tt.domain)
			assert.Equal(t, tt.expected, paths)
		})
	}
}

func TestDataDisksToVirtio(t *testing.T) {
	t.Run("empty list returns nil", func(t *testing.T) {
		disks := dataDisksToVirtio(nil, 'b', false)
		assert.Nil(t, disks)
	})

	t.Run("generates correct disk elements starting at vdb", func(t *testing.T) {
		paths := []string{"/data/vol-1.raw", "/data/vol-2.raw"}
		disks := dataDisksToVirtio(paths, 'b', false)
		require.Len(t, disks, 2)

		assert.Equal(t, "vdb", disks[0].Target.Dev)
		assert.Equal(t, "virtio", disks[0].Target.Bus)
		assert.Equal(t, "raw", disks[0].Driver.Type)
		assert.Equal(t, "caa-csi-0", disks[0].Serial)
		assert.Empty(t, disks[0].Driver.IOMMU)
		assert.Equal(t, "/data/vol-1.raw", disks[0].Source.File.File)

		assert.Equal(t, "vdc", disks[1].Target.Dev)
		assert.Equal(t, "caa-csi-1", disks[1].Serial)
		assert.Equal(t, "/data/vol-2.raw", disks[1].Source.File.File)
	})

	t.Run("s390x starts at vdc with IOMMU on", func(t *testing.T) {
		paths := []string{"/data/vol-1.raw", "/data/vol-2.raw"}
		disks := dataDisksToVirtio(paths, 'c', true)
		require.Len(t, disks, 2)

		assert.Equal(t, "vdc", disks[0].Target.Dev)
		assert.Equal(t, "vdd", disks[1].Target.Dev)
		assert.Equal(t, "on", disks[0].Driver.IOMMU)
		assert.Equal(t, "caa-csi-0", disks[0].Serial)
		assert.Equal(t, "caa-csi-1", disks[1].Serial)
	})

	t.Run("device names increment correctly", func(t *testing.T) {
		paths := make([]string, 3)
		for i := range paths {
			paths[i] = fmt.Sprintf("/data/vol-%d.raw", i)
		}
		disks := dataDisksToVirtio(paths, 'b', false)
		assert.Equal(t, "vdb", disks[0].Target.Dev)
		assert.Equal(t, "vdc", disks[1].Target.Dev)
		assert.Equal(t, "vdd", disks[2].Target.Dev)
	})
}

func TestCreateDomainXMLWithDataDisks(t *testing.T) {
	dataPaths := []string{"/data/csi-vol-1.raw", "/data/csi-vol-2.raw"}

	t.Run("s390x appends data disks from vdc with IOMMU", func(t *testing.T) {
		mockCaps := createMockCaps(archS390x, "/usr/bin/qemu-system-s390x", libvirtxml.CapsGuestMachine{
			Name:      "s390-ccw-virtio",
			Canonical: "s390-ccw-virtio-rhel9.0.0",
		})
		client := &libvirtClient{caps: mockCaps, networkName: testNetworkName}
		cfg := createTestDomainConfig("test-s390x-csi", 2, 2048, testNetworkName, testCiDataISO)
		cfg.dataDisks = dataPaths

		domain, err := createDomainXMLs390x(client, cfg, &vmConfig{})
		require.NoError(t, err)
		require.Len(t, domain.Devices.Disks, 4)

		assert.Equal(t, "vda", domain.Devices.Disks[0].Target.Dev)
		assert.Equal(t, "vdb", domain.Devices.Disks[1].Target.Dev)
		assert.Equal(t, "vdc", domain.Devices.Disks[2].Target.Dev)
		assert.Equal(t, "vdd", domain.Devices.Disks[3].Target.Dev)
		assert.Equal(t, dataPaths[0], domain.Devices.Disks[2].Source.File.File)
		assert.Equal(t, "caa-csi-0", domain.Devices.Disks[2].Serial)
		assert.Equal(t, "caa-csi-1", domain.Devices.Disks[3].Serial)
		assert.Equal(t, "on", domain.Devices.Disks[2].Driver.IOMMU)
		assert.Empty(t, domain.Devices.Disks[1].Serial)
	})

	t.Run("x86_64 appends data disks from vdb without IOMMU", func(t *testing.T) {
		mockCaps := createMockCaps(archX86_64, "/usr/bin/qemu-system-x86_64")
		client := &libvirtClient{caps: mockCaps, networkName: testNetworkName}
		cfg := createTestDomainConfig("test-x86-csi", 2, 2048, testNetworkName, testCiDataISO)
		cfg.dataDisks = dataPaths

		domain, err := createDomainXMLx86_64(client, cfg, &vmConfig{launchSecurityType: NoLaunchSecurity})
		require.NoError(t, err)
		require.Len(t, domain.Devices.Disks, 4)

		assert.Equal(t, "vdb", domain.Devices.Disks[2].Target.Dev)
		assert.Equal(t, "vdc", domain.Devices.Disks[3].Target.Dev)
		assert.Equal(t, "caa-csi-0", domain.Devices.Disks[2].Serial)
		assert.Equal(t, "caa-csi-1", domain.Devices.Disks[3].Serial)
		assert.Empty(t, domain.Devices.Disks[2].Driver.IOMMU)
	})

	t.Run("aarch64 appends data disks from vdb with IOMMU", func(t *testing.T) {
		mockCaps := createMockCaps(archAArch64, "/usr/bin/qemu-system-aarch64", libvirtxml.CapsGuestMachine{
			Name:      "virt",
			Canonical: "virt-4.2",
		})
		client := &libvirtClient{caps: mockCaps, networkName: testNetworkName}
		cfg := createTestDomainConfig("test-aarch64-csi", 2, 2048, testNetworkName, testCloudInitISO)
		cfg.dataDisks = dataPaths

		domain, err := createDomainXMLaarch64(client, cfg, &vmConfig{})
		require.NoError(t, err)
		require.Len(t, domain.Devices.Disks, 4)

		assert.Equal(t, "vda", domain.Devices.Disks[0].Target.Dev)
		assert.Equal(t, "vdb", domain.Devices.Disks[2].Target.Dev)
		assert.Equal(t, "vdc", domain.Devices.Disks[3].Target.Dev)
		assert.Equal(t, "caa-csi-0", domain.Devices.Disks[2].Serial)
		assert.Equal(t, "caa-csi-1", domain.Devices.Disks[3].Serial)
		assert.Equal(t, "on", domain.Devices.Disks[2].Driver.IOMMU)
	})
}

func TestGetGuestForArchType(t *testing.T) {
	tests := []struct {
		name        string
		caps        *libvirtxml.Caps
		arch        string
		ostype      string
		expectError bool
		expectArch  string
	}{
		{
			name:        "find x86_64 guest",
			caps:        createMockCaps(archX86_64, ""),
			arch:        archX86_64,
			ostype:      typeHardwareVirtualMachine,
			expectError: false,
			expectArch:  archX86_64,
		},
		{
			name:        "find s390x guest",
			caps:        createMockCaps(archS390x, ""),
			arch:        archS390x,
			ostype:      typeHardwareVirtualMachine,
			expectError: false,
			expectArch:  archS390x,
		},
		{
			name:        "find aarch64 guest",
			caps:        createMockCaps(archAArch64, ""),
			arch:        archAArch64,
			ostype:      typeHardwareVirtualMachine,
			expectError: false,
			expectArch:  archAArch64,
		},
		{
			name:        "architecture not found",
			caps:        createMockCaps(archX86_64, ""),
			arch:        "invalid-arch",
			ostype:      typeHardwareVirtualMachine,
			expectError: true,
		},
		{
			name: "ostype mismatch",
			caps: &libvirtxml.Caps{
				Guests: []libvirtxml.CapsGuest{
					{
						OSType: "xen",
						Arch: libvirtxml.CapsGuestArch{
							Name: archX86_64,
						},
					},
				},
			},
			arch:        archX86_64,
			ostype:      typeHardwareVirtualMachine,
			expectError: true,
		},
		{
			name: "empty capabilities",
			caps: &libvirtxml.Caps{
				Guests: []libvirtxml.CapsGuest{},
			},
			arch:        archX86_64,
			ostype:      typeHardwareVirtualMachine,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			guest, err := getGuestForArchType(tt.caps, tt.arch, tt.ostype)
			if tt.expectError {
				assert.Error(t, err)
				assert.Nil(t, guest)
				assert.ErrorContains(t, err, "could not find any guests")
			} else {
				assert.NoError(t, err)
				require.NotNil(t, guest)
				assert.Equal(t, tt.expectArch, guest.Arch.Name)
				assert.Equal(t, tt.ostype, guest.OSType)
			}
		})
	}
}

func TestLookupMachine(t *testing.T) {
	tests := []struct {
		name           string
		machines       []libvirtxml.CapsGuestMachine
		targetMachine  string
		expectedResult string
	}{
		{
			name: "find machine with canonical name",
			machines: []libvirtxml.CapsGuestMachine{
				{Name: "pc", Canonical: "pc-i440fx-2.12"},
				{Name: "q35", Canonical: "pc-q35-2.12"},
			},
			targetMachine:  "pc",
			expectedResult: "pc-i440fx-2.12",
		},
		{
			name: "find machine without canonical name",
			machines: []libvirtxml.CapsGuestMachine{
				{Name: "virt"},
				{Name: "pc"},
			},
			targetMachine:  "virt",
			expectedResult: "virt",
		},
		{
			name: "machine not found returns empty string",
			machines: []libvirtxml.CapsGuestMachine{
				{Name: "pc"},
				{Name: "q35"},
			},
			targetMachine:  "nonexistent",
			expectedResult: "",
		},
		{
			name: "s390x machine with canonical",
			machines: []libvirtxml.CapsGuestMachine{
				{Name: "s390-ccw-virtio", Canonical: "s390-ccw-virtio-rhel9.0.0"},
			},
			targetMachine:  "s390-ccw-virtio",
			expectedResult: "s390-ccw-virtio-rhel9.0.0",
		},
		{
			name:           "empty machine list",
			machines:       []libvirtxml.CapsGuestMachine{},
			targetMachine:  "pc",
			expectedResult: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := lookupMachine(tt.machines, tt.targetMachine)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestGetCanonicalMachineName(t *testing.T) {
	tests := []struct {
		name           string
		caps           *libvirtxml.Caps
		arch           string
		virttype       string
		targetMachine  string
		expectedResult string
		expectError    bool
	}{
		{
			name: "find canonical machine in arch machines",
			caps: createMockCaps(archX86_64, "",
				libvirtxml.CapsGuestMachine{Name: "pc", Canonical: "pc-i440fx-2.12"}),
			arch:           archX86_64,
			virttype:       typeHardwareVirtualMachine,
			targetMachine:  "pc",
			expectedResult: "pc-i440fx-2.12",
			expectError:    false,
		},
		{
			name: "find canonical machine in domain machines",
			caps: &libvirtxml.Caps{
				Guests: []libvirtxml.CapsGuest{
					{
						OSType: typeHardwareVirtualMachine,
						Arch: libvirtxml.CapsGuestArch{
							Name: archX86_64,
							Domains: []libvirtxml.CapsGuestDomain{
								{
									Machines: []libvirtxml.CapsGuestMachine{
										{Name: "q35", Canonical: "pc-q35-2.12"},
									},
								},
							},
						},
					},
				},
			},
			arch:           archX86_64,
			virttype:       typeHardwareVirtualMachine,
			targetMachine:  "q35",
			expectedResult: "pc-q35-2.12",
			expectError:    false,
		},
		{
			name: "machine not found returns error",
			caps: createMockCaps(archX86_64, "",
				libvirtxml.CapsGuestMachine{Name: "pc"}),
			arch:          archX86_64,
			virttype:      typeHardwareVirtualMachine,
			targetMachine: "nonexistent",
			expectError:   true,
		},
		{
			name:          "architecture not found returns error",
			caps:          createMockCaps(archX86_64, ""),
			arch:          "invalid-arch",
			virttype:      typeHardwareVirtualMachine,
			targetMachine: "pc",
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := getCanonicalMachineName(tt.caps, tt.arch, tt.virttype, tt.targetMachine)
			if tt.expectError {
				assert.Error(t, err)
				assert.Empty(t, result)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedResult, result)
			}
		})
	}
}

func TestCreateCloudInitISO(t *testing.T) {
	tests := []struct {
		name        string
		vmConfig    *vmConfig
		expectError bool
	}{
		{
			name: "valid cloud-init data",
			vmConfig: &vmConfig{
				name:     "test-vm",
				userData: "#cloud-config\nruncmd:\n  - echo 'Hello World'\n",
			},
			expectError: false,
		},
		{
			name: "empty user data",
			vmConfig: &vmConfig{
				name:     "test-vm",
				userData: "",
			},
			expectError: false,
		},
		{
			name: "large user data",
			vmConfig: &vmConfig{
				name:     "test-vm",
				userData: "#cloud-config\n" + string(make([]byte, 10000)),
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isoData, err := createCloudInitISO(tt.vmConfig)
			if tt.expectError {
				assert.Error(t, err)
				assert.Nil(t, isoData)
			} else {
				assert.NoError(t, err)
				assert.NotEmpty(t, isoData)
			}
		})
	}
}

func TestConfigVerifier(t *testing.T) {
	newConfig := func(overrides func(*Config)) *Config {
		cfg := &Config{
			URI:         "qemu:///system",
			PoolName:    "default",
			NetworkName: testNetworkName,
			VolName:     "podvm-base.qcow2",
			CPU:         1,
			Memory:      512,
		}
		if overrides != nil {
			overrides(cfg)
		}
		return cfg
	}

	tests := []struct {
		name          string
		provider      *libvirtProvider
		expectedError string
	}{
		{
			name: "empty URI fails",
			provider: &libvirtProvider{
				serviceConfig: newConfig(func(c *Config) {
					c.URI = ""
				}),
			},
			expectedError: "URI is empty",
		},
		{
			name: "empty pool name fails",
			provider: &libvirtProvider{
				serviceConfig: newConfig(func(c *Config) {
					c.PoolName = ""
				}),
			},
			expectedError: "pool name is empty",
		},
		{
			name: "empty network name fails",
			provider: &libvirtProvider{
				serviceConfig: newConfig(func(c *Config) {
					c.NetworkName = ""
				}),
			},
			expectedError: "network name is empty",
		},
		{
			name: "empty volume name fails",
			provider: &libvirtProvider{
				serviceConfig: newConfig(func(c *Config) {
					c.VolName = ""
				}),
			},
			expectedError: "volume name is empty",
		},
		{
			name: "zero CPU fails",
			provider: &libvirtProvider{
				serviceConfig: newConfig(func(c *Config) {
					c.CPU = 0
				}),
			},
			expectedError: "CPU must be greater than zero",
		},
		{
			name: "zero memory fails",
			provider: &libvirtProvider{
				serviceConfig: newConfig(func(c *Config) {
					c.Memory = 0
				}),
			},
			expectedError: "memory must be greater than zero",
		},
		{
			name: "invalid cpuset fails",
			provider: &libvirtProvider{
				serviceConfig: newConfig(func(c *Config) {
					c.CPUSet = "ABC"
				}),
			},
			expectedError: "invalid CPUSet format",
		},
		{
			name: "invalid cpuset with mixed alphanumeric fails",
			provider: &libvirtProvider{
				serviceConfig: newConfig(func(c *Config) {
					c.CPUSet = "0,a,2"
				}),
			},
			expectedError: "invalid CPUSet format",
		},
		{
			name: "valid cpuset passes",
			provider: &libvirtProvider{
				serviceConfig: newConfig(func(c *Config) {
					c.CPUSet = "0,2,4-7"
				}),
			},
			expectedError: "",
		},
		{
			name: "valid config passes",
			provider: &libvirtProvider{
				serviceConfig: newConfig(nil),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.provider.ConfigVerifier()
			if tc.expectedError == "" {
				assert.NoError(t, err)
				return
			}

			assert.Error(t, err)
			assert.Contains(t, err.Error(), tc.expectedError)
		})
	}
}

func TestValidateCPUSet(t *testing.T) {
	testCases := []struct {
		name        string
		cpuset      string
		expectError bool
		errorMsg    string
	}{
		{
			name:        "valid comma-separated",
			cpuset:      "0,2,4,6",
			expectError: false,
		},
		{
			name:        "valid range",
			cpuset:      "0-3",
			expectError: false,
		},
		{
			name:        "valid mixed format",
			cpuset:      "0,2,4-7,10",
			expectError: false,
		},
		{
			name:        "empty cpuset is valid",
			cpuset:      "",
			expectError: false,
		},
		{
			name:        "invalid alphabetic characters",
			cpuset:      "ABC",
			expectError: true,
			errorMsg:    "invalid CPUSet format",
		},
		{
			name:        "invalid mixed alphanumeric",
			cpuset:      "0,a,2",
			expectError: true,
			errorMsg:    "invalid CPUSet format",
		},
		{
			name:        "invalid incomplete range",
			cpuset:      "0-",
			expectError: true,
			errorMsg:    "invalid CPUSet format",
		},
		{
			name:        "invalid leading dash",
			cpuset:      "-3",
			expectError: true,
			errorMsg:    "invalid CPUSet format",
		},
		{
			name:        "invalid special characters",
			cpuset:      "0,2@4",
			expectError: true,
			errorMsg:    "invalid CPUSet format",
		},
		{
			name:        "invalid trailing comma",
			cpuset:      "0,2,",
			expectError: true,
			errorMsg:    "invalid CPUSet format",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateCPUSet(tc.cpuset)
			if tc.expectError {
				assert.Error(t, err, "Expected error for cpuset: %s", tc.cpuset)
				if tc.errorMsg != "" {
					assert.Contains(t, err.Error(), tc.errorMsg)
				}
			} else {
				assert.NoError(t, err, "Expected no error for cpuset: %s", tc.cpuset)
			}
		})
	}
}

func TestCPUSetInDomainXML(t *testing.T) {
	checkConfig(t)

	client, err := NewLibvirtClient(testCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.connection.Close()

	testCases := []struct {
		name           string
		cpuset         string
		expectedCPUSet string
	}{
		{
			name:           "with cpuset specified",
			cpuset:         "0,2,4,6",
			expectedCPUSet: "0,2,4,6",
		},
		{
			name:           "with cpuset range",
			cpuset:         "0-3",
			expectedCPUSet: "0-3",
		},
		{
			name:           "with empty cpuset",
			cpuset:         "",
			expectedCPUSet: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vm := vmConfig{
				cpuset: tc.cpuset,
			}

			domainCfg := domainConfig{
				name:        "TestCPUSet",
				cpu:         4,
				mem:         4096,
				networkName: client.networkName,
				bootDisk:    "/var/lib/libvirt/images/root.qcow2",
				cidataDisk:  "/var/lib/libvirt/images/cidata.iso",
			}

			domCfg, err := createDomainXML(client, &domainCfg, &vm)
			if err != nil {
				t.Error(err)
				return
			}

			assert.Equal(t, tc.expectedCPUSet, domCfg.VCPU.CPUSet,
				"CPUSet should be set correctly in domain XML")
		})
	}
}

func TestCPUSetXMLMarshaling(t *testing.T) {
	// Test that CPUSet is correctly marshaled to XML without requiring libvirt connection
	testCases := []struct {
		name           string
		cpuset         string
		expectedSubstr string
	}{
		{
			name:           "cpuset with comma-separated values",
			cpuset:         "0,2,4,6",
			expectedSubstr: `cpuset="0,2,4,6"`,
		},
		{
			name:           "cpuset with range",
			cpuset:         "0-7",
			expectedSubstr: `cpuset="0-7"`,
		},
		{
			name:           "cpuset with mixed format",
			cpuset:         "0,2,4-7,10",
			expectedSubstr: `cpuset="0,2,4-7,10"`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			domain := &libvirtxml.Domain{
				Type: "kvm",
				Name: "test-vm",
				VCPU: &libvirtxml.DomainVCPU{
					Value:  4,
					CPUSet: tc.cpuset,
				},
			}

			xmlStr, err := domain.Marshal()
			if err != nil {
				t.Errorf("Failed to marshal domain XML: %v", err)
				return
			}

			assert.Contains(t, xmlStr, tc.expectedSubstr,
				"Marshaled XML should contain cpuset attribute")
		})
	}
}

func TestGetLaunchSecurityType(t *testing.T) {
	tests := []struct {
		name     string
		model    string
		expected LaunchSecurityType
	}{
		{name: "s390x returns S390PV", model: archS390x, expected: S390PV},
		{name: "x86_64 returns NoLaunchSecurity", model: archX86_64, expected: NoLaunchSecurity},
		{name: "unknown arch returns NoLaunchSecurity", model: "riscv64", expected: NoLaunchSecurity},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &libvirtClient{
				nodeInfo: &libvirt.NodeInfo{Model: tc.model},
			}
			got, err := GetLaunchSecurityType(client)
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, got)
		})
	}
}

func TestGetLaunchSecurityTypeNilNodeInfo(t *testing.T) {
	client := &libvirtClient{}
	_, err := GetLaunchSecurityType(client)
	assert.Error(t, err)
}

func createMockCaps(arch, emulator string, machines ...libvirtxml.CapsGuestMachine) *libvirtxml.Caps {
	return &libvirtxml.Caps{
		Guests: []libvirtxml.CapsGuest{
			{
				OSType: typeHardwareVirtualMachine,
				Arch: libvirtxml.CapsGuestArch{
					Name:     arch,
					Emulator: emulator,
					Machines: machines,
				},
			},
		},
	}
}

// TestCreateDomainXMLArchitecturesWithMocks tests domain XML generation for s390x and aarch64 architectures using mocks
func TestCreateDomainXMLArchitecturesWithMocks(t *testing.T) {
	tests := []struct {
		name                 string
		arch                 string
		vmName               string
		cpu                  uint
		mem                  uint
		cidataDisk           string
		emulator             string
		machineName          string
		machineCanonical     string
		createFunc           func(*libvirtClient, *domainConfig, *vmConfig) (*libvirtxml.Domain, error)
		expectedFirmware     string
		expectSCSIController bool
		expectedCPUMode      string
	}{
		{
			name:             "s390x architecture",
			arch:             archS390x,
			vmName:           "test-s390x-vm",
			cpu:              2,
			mem:              2048,
			cidataDisk:       testCiDataISO,
			emulator:         "/usr/bin/qemu-system-s390x",
			machineName:      "s390-ccw-virtio",
			machineCanonical: "s390-ccw-virtio-rhel9.0.0",
			createFunc:       createDomainXMLs390x,
			expectedCPUMode:  cpuModeHostModel,
		},
		{
			name:                 "aarch64 architecture",
			arch:                 archAArch64,
			vmName:               "test-aarch64-vm",
			cpu:                  4,
			mem:                  4096,
			cidataDisk:           testCloudInitISO,
			emulator:             "/usr/bin/qemu-system-aarch64",
			machineName:          "virt",
			machineCanonical:     "virt-4.2",
			createFunc:           createDomainXMLaarch64,
			expectedFirmware:     "efi",
			expectSCSIController: true,
			expectedCPUMode:      cpuModeHostPassthrough,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock capabilities
			mockCaps := createMockCaps(tt.arch, tt.emulator, libvirtxml.CapsGuestMachine{
				Name:      tt.machineName,
				Canonical: tt.machineCanonical,
			})

			mockClient := &libvirtClient{
				caps:        mockCaps,
				networkName: testNetworkName,
			}

			cfg := createTestDomainConfig(tt.vmName, tt.cpu, tt.mem, testNetworkName, tt.cidataDisk)

			vm := &vmConfig{}

			domain, err := tt.createFunc(mockClient, cfg, vm)
			assert.NoError(t, err)
			require.NotNil(t, domain)

			// Verify domain properties
			assert.Equal(t, "kvm", domain.Type)
			assert.Equal(t, tt.vmName, domain.Name)
			assert.Equal(t, tt.cpu, domain.VCPU.Value)
			assert.Equal(t, tt.mem, domain.Memory.Value)
			assert.Equal(t, tt.arch, domain.OS.Type.Arch)
			assert.Equal(t, tt.machineCanonical, domain.OS.Type.Machine)

			if tt.expectedFirmware != "" {
				assert.Equal(t, tt.expectedFirmware, domain.OS.Firmware)
			}

			// Verify disks
			assert.Len(t, domain.Devices.Disks, 2)
			assert.Equal(t, testBootDisk, domain.Devices.Disks[0].Source.File.File)
			assert.Equal(t, "on", domain.Devices.Disks[0].Driver.IOMMU)
			assert.Equal(t, tt.cidataDisk, domain.Devices.Disks[1].Source.File.File)

			// Verify network interface has IOMMU
			assert.Len(t, domain.Devices.Interfaces, 1)
			assert.Equal(t, "on", domain.Devices.Interfaces[0].Driver.IOMMU)

			// Verify SCSI controller if expected
			if tt.expectSCSIController {
				assert.Len(t, domain.Devices.Controllers, 1)
				assert.Equal(t, "scsi", domain.Devices.Controllers[0].Type)
			}

			// Verify CPU mode is set as expected for the architecture
			if tt.expectedCPUMode != "" {
				require.NotNil(t, domain.CPU, "CPU configuration should be set")
				assert.Equal(t, tt.expectedCPUMode, domain.CPU.Mode)
			}
		})
	}
}

func TestCreateDomainXMLs390xLaunchSecurity(t *testing.T) {
	mockCaps := createMockCaps(archS390x, "/usr/bin/qemu-system-s390x", libvirtxml.CapsGuestMachine{
		Name:      "s390-ccw-virtio",
		Canonical: "s390-ccw-virtio-rhel9.0.0",
	})
	mockClient := &libvirtClient{
		caps:        mockCaps,
		networkName: testNetworkName,
	}
	cfg := createTestDomainConfig("test-s390x-sec", 2, 2048, testNetworkName, testCiDataISO)

	tests := []struct {
		name           string
		launchSecurity LaunchSecurityType
		expectedError  string
		expectS390PV   bool
	}{
		{
			name:           "S390PV emits launchSecurity element",
			launchSecurity: S390PV,
			expectS390PV:   true,
		},
		{
			name:           "NoLaunchSecurity omits launchSecurity element",
			launchSecurity: NoLaunchSecurity,
			expectS390PV:   false,
		},
		{
			name:           "unknown security type returns error",
			launchSecurity: LaunchSecurityType(99),
			expectedError:  "launch security type unknown is not supported for s390x",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vm := &vmConfig{launchSecurityType: tt.launchSecurity}
			domain, err := createDomainXMLs390x(mockClient, cfg, vm)

			if tt.expectedError != "" {
				assert.EqualError(t, err, tt.expectedError)
				assert.Nil(t, domain)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, domain)

			if tt.expectS390PV {
				require.NotNil(t, domain.LaunchSecurity, "LaunchSecurity should be set for S390PV")
				assert.NotNil(t, domain.LaunchSecurity.S390PV, "S390PV field should be non-nil")
			} else {
				assert.Nil(t, domain.LaunchSecurity, "LaunchSecurity should be nil for NoLaunchSecurity")
			}
		})
	}
}

// TestCreateDomainXMLx86_64 tests x86_64 domain XML generation
func TestCreateDomainXMLx86_64(t *testing.T) {
	mockCaps := createMockCaps(archX86_64, "/usr/bin/qemu-system-x86_64")

	mockClient := &libvirtClient{
		caps:        mockCaps,
		networkName: testNetworkName,
	}

	tests := []struct {
		name          string
		cfg           *domainConfig
		vm            *vmConfig
		expectError   bool
		checkFirmware bool
		expectedFW    string
	}{
		{
			name: "basic x86_64 domain",
			cfg:  createTestDomainConfig("test-x86-vm", 2, 2048, testNetworkName, testCiDataISO),
			vm: &vmConfig{
				launchSecurityType: NoLaunchSecurity,
			},
			expectError: false,
		},
		{
			name: "x86_64 with firmware",
			cfg:  createTestDomainConfig("test-x86-fw-vm", 4, 4096, testNetworkName, testCiDataISO),
			vm: &vmConfig{
				launchSecurityType: NoLaunchSecurity,
				firmware:           "/usr/share/OVMF/OVMF_CODE.fd",
			},
			expectError:   false,
			checkFirmware: true,
			expectedFW:    "efi",
		},
		{
			name: "unsupported security type",
			cfg:  createTestDomainConfig("test-x86-sec-vm", 2, 2048, testNetworkName, testCiDataISO),
			vm: &vmConfig{
				launchSecurityType: S390PV, // Not supported on x86_64
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			domain, err := createDomainXMLx86_64(mockClient, tt.cfg, tt.vm)

			if tt.expectError {
				assert.Error(t, err)
				assert.Nil(t, domain)
				return
			}

			assert.NoError(t, err)
			require.NotNil(t, domain)

			// Verify basic properties
			assert.Equal(t, "kvm", domain.Type)
			assert.Equal(t, tt.cfg.name, domain.Name)
			assert.Equal(t, tt.cfg.cpu, domain.VCPU.Value)
			assert.Equal(t, tt.cfg.mem, domain.Memory.Value)
			assert.Equal(t, archX86_64, domain.OS.Type.Arch)

			// Verify disks
			assert.Len(t, domain.Devices.Disks, 2)
			assert.Equal(t, tt.cfg.bootDisk, domain.Devices.Disks[0].Source.File.File)
			assert.Equal(t, tt.cfg.cidataDisk, domain.Devices.Disks[1].Source.File.File)

			// Check firmware if specified
			if tt.checkFirmware {
				assert.NotEmpty(t, domain.OS.Loader)
				assert.Equal(t, tt.vm.firmware, domain.OS.Loader.Path)
				assert.Equal(t, tt.expectedFW, domain.OS.Firmware)
			}
		})
	}
}

// TestCreateDomainXML tests the architecture-based domain XML dispatcher
func TestCreateDomainXML(t *testing.T) {
	tests := []struct {
		name         string
		arch         string
		expectedArch string
	}{
		{
			name:         "s390x architecture",
			arch:         archS390x,
			expectedArch: archS390x,
		},
		{
			name:         "aarch64 architecture",
			arch:         archAArch64,
			expectedArch: archAArch64,
		},
		{
			name:         "x86_64 architecture (default)",
			arch:         archX86_64,
			expectedArch: archX86_64,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create appropriate mock capabilities using helper function
			var mockCaps *libvirtxml.Caps
			switch tt.arch {
			case archS390x:
				mockCaps = createMockCaps(archS390x, "/usr/bin/qemu-system-s390x",
					libvirtxml.CapsGuestMachine{Name: "s390-ccw-virtio", Canonical: "s390-ccw-virtio-rhel9.0.0"})
			case archAArch64:
				mockCaps = createMockCaps(archAArch64, "/usr/bin/qemu-system-aarch64",
					libvirtxml.CapsGuestMachine{Name: "virt", Canonical: "virt-4.2"})
			default:
				mockCaps = createMockCaps(archX86_64, "/usr/bin/qemu-system-x86_64")
			}

			mockClient := &libvirtClient{
				caps:        mockCaps,
				networkName: testNetworkName,
				nodeInfo:    &libvirt.NodeInfo{Model: tt.arch},
			}

			cfg := createTestDomainConfig("test-vm", 2, 2048, testNetworkName, testCiDataISO)

			vm := &vmConfig{
				launchSecurityType: NoLaunchSecurity,
			}

			domain, err := createDomainXML(mockClient, cfg, vm)
			assert.NoError(t, err)
			require.NotNil(t, domain)
			assert.Equal(t, tt.expectedArch, domain.OS.Type.Arch)
		})
	}
}

// TestVerifyDomainXMLIOMMU tests IOMMU verification for s390x and aarch64
func TestVerifyDomainXMLIOMMU(t *testing.T) {
	tests := []struct {
		name        string
		domain      *libvirtxml.Domain
		expectError bool
		errorMsg    string
	}{
		{
			name: "s390x with proper IOMMU on disks and interfaces",
			domain: &libvirtxml.Domain{
				OS: &libvirtxml.DomainOS{
					Type: &libvirtxml.DomainOSType{Arch: archS390x},
				},
				Devices: &libvirtxml.DomainDeviceList{
					Disks: []libvirtxml.DomainDisk{
						{
							Target: &libvirtxml.DomainDiskTarget{Bus: "virtio"},
							Driver: &libvirtxml.DomainDiskDriver{IOMMU: "on"},
						},
					},
					Interfaces: []libvirtxml.DomainInterface{
						{
							Model:  &libvirtxml.DomainInterfaceModel{Type: "virtio"},
							Driver: &libvirtxml.DomainInterfaceDriver{IOMMU: "on"},
						},
					},
				},
			},
			expectError: false,
		},
		{
			name: "s390x missing IOMMU on disk",
			domain: &libvirtxml.Domain{
				OS: &libvirtxml.DomainOS{
					Type: &libvirtxml.DomainOSType{Arch: archS390x},
				},
				Devices: &libvirtxml.DomainDeviceList{
					Disks: []libvirtxml.DomainDisk{
						{
							Target: &libvirtxml.DomainDiskTarget{Bus: "virtio"},
							Driver: &libvirtxml.DomainDiskDriver{}, // Missing IOMMU
						},
					},
				},
			},
			expectError: true,
			errorMsg:    "does not have IOMMU assigned",
		},
		{
			name: "aarch64 missing IOMMU on interface",
			domain: &libvirtxml.Domain{
				OS: &libvirtxml.DomainOS{
					Type: &libvirtxml.DomainOSType{Arch: archAArch64},
				},
				Devices: &libvirtxml.DomainDeviceList{
					Interfaces: []libvirtxml.DomainInterface{
						{
							Model:  &libvirtxml.DomainInterfaceModel{Type: "virtio"},
							Driver: &libvirtxml.DomainInterfaceDriver{}, // Missing IOMMU
						},
					},
				},
			},
			expectError: true,
			errorMsg:    "does not have IOMMU assigned",
		},
		{
			name: "x86_64 does not require IOMMU",
			domain: &libvirtxml.Domain{
				OS: &libvirtxml.DomainOS{
					Type: &libvirtxml.DomainOSType{Arch: archX86_64},
				},
				Devices: &libvirtxml.DomainDeviceList{
					Disks: []libvirtxml.DomainDisk{
						{
							Target: &libvirtxml.DomainDiskTarget{Bus: "virtio"},
							Driver: &libvirtxml.DomainDiskDriver{}, // No IOMMU required
						},
					},
				},
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := verifyDomainXML(tt.domain)
			if tt.expectError {
				assert.ErrorContains(t, err, tt.errorMsg)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestNormalizeRootDiskSize calls the production helper directly so that any
// change to the defaulting logic in CreateDomain is automatically caught here.
func TestNormalizeRootDiskSize(t *testing.T) {
	testCases := []struct {
		name     string
		input    uint64
		expected uint64
	}{
		{"zero returns default", 0, defaultRootDiskSize},
		{"explicit 20 GiB preserved", 20, 20},
		{"minimum 1 GiB preserved", 1, 1},
		{"large 500 GiB preserved", 500, 500},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, normalizeRootDiskSize(tc.input))
		})
	}
}

// TestVolumeCapacityBytes calls the production helper directly and covers the
// GiB→bytes conversion, the backing-image floor guard, and overflow detection.
func TestVolumeCapacityBytes(t *testing.T) {
	const gib = uint64(1024 * 1024 * 1024)

	testCases := []struct {
		name                 string
		volSizeGiB           uint64
		backingCapacityBytes uint64
		expectedBytes        uint64
		wantErr              bool
	}{
		{
			name:                 "requested size larger than backing image",
			volSizeGiB:           20,
			backingCapacityBytes: 10 * gib,
			expectedBytes:        20 * gib,
		},
		{
			name:                 "backing image larger than requested size",
			volSizeGiB:           10,
			backingCapacityBytes: 15 * gib,
			expectedBytes:        15 * gib,
		},
		{
			name:                 "requested size equal to backing image",
			volSizeGiB:           10,
			backingCapacityBytes: 10 * gib,
			expectedBytes:        10 * gib,
		},
		{
			name:                 "GiB to bytes conversion is correct",
			volSizeGiB:           1,
			backingCapacityBytes: 0,
			expectedBytes:        gib,
		},
		{
			// uint64 overflows at volSizeGiB >= 17179869184 (16 EiB).
			// max uint64 (18446744073709551615) is well above that threshold.
			name:       "max uint64 GiB overflows",
			volSizeGiB: ^uint64(0),
			wantErr:    true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := volumeCapacityBytes(tc.volSizeGiB, tc.backingCapacityBytes)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expectedBytes, got)
			}
		})
	}
}

// TestNewDefVolumeCapacity verifies that newDefVolume creates a volume definition
// with the expected initial capacity.
func TestNewDefVolumeCapacity(t *testing.T) {
	testCases := []struct {
		name         string
		volName      string
		expectedUnit string
	}{
		{
			name:         "root volume has bytes capacity unit",
			volName:      "podvm-root.qcow2",
			expectedUnit: "bytes",
		},
		{
			name:         "cloudinit volume has bytes capacity unit",
			volName:      "podvm-cloudinit.iso",
			expectedUnit: "bytes",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vol := newDefVolume(tc.volName)

			require.NotNil(t, vol.Capacity, "volume capacity should not be nil")
			assert.Equal(t, tc.expectedUnit, vol.Capacity.Unit,
				"volume capacity unit should be bytes")
			assert.Equal(t, "qcow2", vol.Target.Format.Type,
				"volume format should be qcow2")
			assert.Equal(t, tc.volName, vol.Name,
				"volume name should match input")
		})
	}
}

// TestCreateDomainExistingDomain covers the shut-off sub-case of the adoption path.
//
// A domain that was defined but never started has no DHCP lease, so
// getDomainIPs returns an immediate unrecoverable error ("domain is not
// running"). The adoption path must propagate that as an error while
// returning a non-nil instance carrying the UUID so the caller can clean up.
func TestCreateDomainExistingDomain(t *testing.T) {
	checkConfig(t)

	client, err := NewLibvirtClient(testCfg)
	require.NoError(t, err)
	defer client.connection.Close()

	// Use the host architecture so the XML is accepted on both x86_64 and s390x.
	hostArch := client.nodeInfo.Model
	if hostArch == "" {
		hostArch = archX86_64
	}

	const domName = "TestCreateDomainExistingShutOff"

	minimalXML := `<domain type='kvm'><name>` + domName + `</name>` +
		`<memory unit='MiB'>64</memory><vcpu>1</vcpu>` +
		`<os><type arch='` + hostArch + `'>hvm</type></os></domain>`
	dom, defErr := client.connection.DomainDefineXML(minimalXML)
	require.NoError(t, defErr, "failed to pre-create domain for test")

	expectedUUID, uuidErr := dom.GetUUIDString()
	require.NoError(t, uuidErr)
	require.NoError(t, dom.Free())

	t.Cleanup(func() {
		d, lookupErr := client.connection.LookupDomainByName(domName)
		if lookupErr != nil {
			return
		}
		_ = d.Undefine()
		_ = d.Free()
	})

	v := &vmConfig{name: domName}
	result, createErr := CreateDomain(context.Background(), client, v)

	require.Error(t, createErr, "shut-off domain must return an error")
	assert.ErrorContains(t, createErr, expectedUUID,
		"error message must contain the UUID so the caller can log and clean up")
	require.NotNil(t, result, "result must be non-nil so caller can invoke DeleteInstance")
	require.NotNil(t, result.instance)
	assert.Equal(t, expectedUUID, result.instance.instanceID,
		"instanceID must equal the existing domain UUID for cleanup")
}

// TestCreateDomainNoExistingDomain verifies that a missing domain falls through to the normal create path.
func TestCreateDomainNoExistingDomain(t *testing.T) {
	checkConfig(t)

	client, err := NewLibvirtClient(testCfg)
	require.NoError(t, err)
	defer client.connection.Close()

	v := &vmConfig{
		name:    "TestCreateDomainNonExistent",
		volName: "nonexistent-backing.qcow2",
	}

	_, err = CreateDomain(context.Background(), client, v)
	require.Error(t, err, "expected error from missing volume, not from domain lookup")
	assert.ErrorContains(t, err, "volume")
}

func TestWaitForDomainIPs(t *testing.T) {
	testIP := netip.MustParseAddr("192.168.122.50")

	tests := []struct {
		name          string
		retries       uint
		delay         time.Duration
		failCount     int // number of attempts returning empty IPs before success; set > retries to never succeed
		returnErr     error
		wantErr       bool
		expectedError string
		wantCallCount int
		wantIPs       []netip.Addr
	}{
		{
			name:          "succeeds on first attempt",
			retries:       5,
			delay:         10 * time.Millisecond,
			failCount:     0,
			wantErr:       false,
			wantCallCount: 1,
			wantIPs:       []netip.Addr{testIP},
		},
		{
			name:          "succeeds after retries",
			retries:       5,
			delay:         10 * time.Millisecond,
			failCount:     2,
			wantErr:       false,
			wantCallCount: 3,
			wantIPs:       []netip.Addr{testIP},
		},
		{
			name:          "fails when retries exhausted",
			retries:       3,
			delay:         10 * time.Millisecond,
			failCount:     4, // greater than retries — never succeeds within the budget
			wantErr:       true,
			expectedError: "domain has no IPs assigned yet",
			wantCallCount: 3,
		},
		{
			name:          "fails immediately on unrecoverable error without retrying",
			retries:       5,
			delay:         10 * time.Millisecond,
			returnErr:     errors.New("fatal libvirt query failure"),
			wantErr:       true,
			expectedError: "internal error on getting domain IPs: fatal libvirt query failure",
			wantCallCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callCount := 0
			getIPs := func() ([]netip.Addr, error) {
				callCount++
				if tt.returnErr != nil {
					return nil, tt.returnErr
				}
				if callCount <= tt.failCount {
					return []netip.Addr{}, nil
				}
				return []netip.Addr{testIP}, nil
			}

			ips, err := waitForDomainIPs(context.Background(), getIPs, tt.retries, tt.delay)

			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, ips)
				if tt.expectedError != "" {
					assert.ErrorContains(t, err, tt.expectedError)
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.wantIPs, ips)
			}
			assert.Equal(t, tt.wantCallCount, callCount)
		})
	}
}

// TestWaitForDomainIPs_ContextCancellation verifies that context cancellation
// aborts domain IP polling promptly.
func TestWaitForDomainIPs_ContextCancellation(t *testing.T) {
	testIP := netip.MustParseAddr("192.168.122.50")

	t.Run("pre-cancelled context aborts without calling getIPs", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		callCount := 0
		getIPs := func() ([]netip.Addr, error) {
			callCount++
			return []netip.Addr{testIP}, nil
		}

		ips, err := waitForDomainIPs(ctx, getIPs, 5, 10*time.Millisecond)
		require.Error(t, err)
		assert.Nil(t, ips)
		assert.Equal(t, 0, callCount, "should not call getIPs if context is already cancelled")
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("mid-flight cancellation stops retries", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		callCount := 0
		getIPs := func() ([]netip.Addr, error) {
			callCount++
			if callCount == 2 {
				cancel()
			}
			return []netip.Addr{}, nil
		}

		ips, err := waitForDomainIPs(ctx, getIPs, 10, 20*time.Millisecond)
		require.Error(t, err)
		assert.Nil(t, ips)
		assert.LessOrEqual(t, callCount, 3, "retries must stop promptly after cancellation")
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestNewCleanupContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cleanupCtx, cleanupCancel := newCleanupContext(ctx)
	defer cleanupCancel()

	assert.NoError(t, cleanupCtx.Err(), "cleanup context must ignore caller cancellation")
	deadline, ok := cleanupCtx.Deadline()
	require.True(t, ok, "cleanup context must be bounded")
	assert.WithinDuration(t, time.Now().Add(defaultCleanupTimeout), deadline, time.Minute)
}

// createUnbootableBaseVolume creates a 3-byte garbage qcow2 volume: libvirt
// accepts it but QEMU crashes immediately on start, leaving the domain
// defined-but-shut-off with no IP. The returned func deletes the volume.
func createUnbootableBaseVolume(t *testing.T, client *libvirtClient, baseVolName string) (cleanup func()) {
	t.Helper()

	pool, err := client.connection.LookupStoragePoolByName(client.poolName)
	require.NoError(t, err, "storage pool %q not found", client.poolName)
	defer pool.Free() //nolint:errcheck

	// Remove any stale volume from a previous interrupted run.
	if stale, lerr := pool.LookupStorageVolByName(baseVolName); lerr == nil {
		_ = stale.Delete(0)
		_ = stale.Free()
	}

	volXML := `<volume type='file'><name>` + baseVolName + `</name>` +
		`<capacity unit='bytes'>4096</capacity>` +
		`<target><format type='qcow2'/></target></volume>`
	baseVol, err := pool.StorageVolCreateXML(volXML, 0)
	require.NoError(t, err)
	cleanup = func() {
		if v, lerr := getVolume(client, baseVolName); lerr == nil {
			_ = v.Delete(0)
			_ = v.Free()
		}
	}

	stream, err := client.connection.NewStream(0)
	require.NoError(t, err)
	require.NoError(t, baseVol.Upload(stream, 0, 3, 0))
	_, err = stream.Send([]byte("abc"))
	require.NoError(t, err)
	require.NoError(t, stream.Finish())
	require.NoError(t, stream.Free())
	require.NoError(t, baseVol.Free())
	return cleanup
}

// TestCreateDomainBootFailureReturnsInstanceForCleanup verifies that CreateDomain returns
// a non-nil result with a populated instanceID when the VM crashes immediately after
// starting, so the caller can invoke DeleteDomain for cleanup.
func TestCreateDomainBootFailureReturnsInstanceForCleanup(t *testing.T) {
	checkConfig(t)

	client, err := NewLibvirtClient(testCfg)
	require.NoError(t, err)
	defer client.connection.Close()

	const baseVolName = "TestBootFailure-base.qcow2"
	const domName = "TestCreateDomainBootFailure"

	defer createUnbootableBaseVolume(t, client, baseVolName)()

	if d, lerr := client.connection.LookupDomainByName(domName); lerr == nil {
		_ = d.Destroy()
		_ = d.Undefine()
		_ = d.Free()
	}

	vm := &vmConfig{
		name:               domName,
		cpu:                1,
		mem:                512,
		rootDiskSize:       1,
		volName:            baseVolName,
		launchSecurityType: NoLaunchSecurity,
	}

	result, createErr := CreateDomain(context.Background(), client, vm)

	require.Error(t, createErr)
	require.NotNil(t, result)
	require.NotNil(t, result.instance)
	assert.NotEmpty(t, result.instance.instanceID)

	cleanupErr := DeleteDomain(context.Background(), client, result.instance.instanceID)
	assert.NoError(t, cleanupErr)
	_, lookupErr := client.connection.LookupDomainByName(domName)
	assert.Error(t, lookupErr, "domain must be removed by DeleteDomain")
}

// TestDeleteDomainCanceledContext verifies that DeleteDomain removes the domain
// and its volumes even when the caller's context is already canceled, as
// happens when the gRPC request behind DestroySandbox is closed.
func TestDeleteDomainCanceledContext(t *testing.T) {
	checkConfig(t)

	client, err := NewLibvirtClient(testCfg)
	require.NoError(t, err)
	defer client.connection.Close()

	const baseVolName = "TestDeleteCanceled-base.qcow2"
	const domName = "TestDeleteDomainCanceledContext"

	defer createUnbootableBaseVolume(t, client, baseVolName)()

	if d, lerr := client.connection.LookupDomainByName(domName); lerr == nil {
		_ = d.Destroy()
		_ = d.Undefine()
		_ = d.Free()
	}

	vm := &vmConfig{
		name:               domName,
		cpu:                1,
		mem:                512,
		rootDiskSize:       1,
		volName:            baseVolName,
		launchSecurityType: NoLaunchSecurity,
	}

	result, createErr := CreateDomain(context.Background(), client, vm)
	require.Error(t, createErr)
	require.NotNil(t, result)
	require.NotNil(t, result.instance)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.NoError(t, DeleteDomain(ctx, client, result.instance.instanceID))

	_, lookupErr := client.connection.LookupDomainByName(domName)
	assert.Error(t, lookupErr, "domain must be removed")
	for _, volName := range []string{RootVolumeName(domName), CloudInitVolumeName(domName)} {
		exists, existsErr := volumeExists(client, volName)
		require.NoError(t, existsErr)
		assert.False(t, exists, "volume %s must be removed", volName)
	}
}

func TestIsLibvirtErrorCode(t *testing.T) {
	noDomain := libvirt.Error{Code: libvirt.ERR_NO_DOMAIN}

	tests := []struct {
		name  string
		err   error
		codes []libvirt.ErrorNumber
		want  bool
	}{
		{"nil error", nil, []libvirt.ErrorNumber{libvirt.ERR_NO_DOMAIN}, false},
		{"non-libvirt error", errors.New("boom"), []libvirt.ErrorNumber{libvirt.ERR_NO_DOMAIN}, false},
		{"matching code", noDomain, []libvirt.ErrorNumber{libvirt.ERR_NO_DOMAIN}, true},
		{"wrapped matching code", fmt.Errorf("lookup: %w", noDomain), []libvirt.ErrorNumber{libvirt.ERR_NO_DOMAIN}, true},
		{"one of several codes", noDomain, []libvirt.ErrorNumber{libvirt.ERR_NO_SUPPORT, libvirt.ERR_NO_DOMAIN}, true},
		{"different code", noDomain, []libvirt.ErrorNumber{libvirt.ERR_NO_STORAGE_VOL}, false},
		{"no codes", noDomain, nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isLibvirtErrorCode(tt.err, tt.codes...))
		})
	}
}

func TestDeleteDomainAlreadyGone(t *testing.T) {
	checkConfig(t)

	client, err := NewLibvirtClient(testCfg)
	require.NoError(t, err)
	defer client.connection.Close()

	const missingUUID = "00000000-0000-0000-0000-000000000000"
	assert.NoError(t, DeleteDomain(context.Background(), client, missingUUID))
}

func TestVolumeExistsMissingVolume(t *testing.T) {
	checkConfig(t)

	client, err := NewLibvirtClient(testCfg)
	require.NoError(t, err)
	defer client.connection.Close()

	exists, err := volumeExists(client, "TestVolumeExistsMissingVolume-does-not-exist.qcow2")
	assert.NoError(t, err)
	assert.False(t, exists)

	err = deleteVolumeByPath(context.Background(), client, "/nonexistent/TestVolumeExistsMissingVolume.qcow2")
	assert.ErrorIs(t, err, ErrVolumeNotFound)
}
