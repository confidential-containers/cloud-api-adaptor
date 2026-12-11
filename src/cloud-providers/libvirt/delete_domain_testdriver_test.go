//go:build cgo

// (C) Copyright Confidential Containers Contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	libvirt "libvirt.org/go/libvirt"
)

// These tests use libvirt's in-memory "test" driver, so unlike the tests that
// call checkConfig they need no libvirtd and are never skipped in CI.
const (
	testDriverURI      = "test:///default"
	testDriverPoolName = "default-pool"
)

func newTestDriverClient(t *testing.T) *libvirtClient {
	t.Helper()

	conn, err := libvirt.NewConnect(testDriverURI)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = conn.Close() })

	pool, err := conn.LookupStoragePoolByName(testDriverPoolName)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Free() })

	return &libvirtClient{connection: conn, pool: pool, poolName: testDriverPoolName}
}

// defineActiveDomainWithVolumes creates a running domain backed by root and
// cloud-init volumes, like CreateDomain does, and returns the volume names.
func defineActiveDomainWithVolumes(t *testing.T, client *libvirtClient, name, uuid string) (rootVol, isoVol string) {
	t.Helper()

	rootVol = RootVolumeName(name)
	isoVol = CloudInitVolumeName(name)

	// Best-effort removal so a failed DeleteDomain does not leak into other
	// tests sharing the process-wide test driver.
	t.Cleanup(func() {
		if d, lerr := client.connection.LookupDomainByName(name); lerr == nil {
			_ = d.Destroy()
			_ = d.Undefine()
			_ = d.Free()
		}
		for _, volName := range []string{rootVol, isoVol} {
			if v, lerr := getVolume(client, volName); lerr == nil {
				_ = v.Delete(0)
				_ = v.Free()
			}
		}
	})

	paths := make(map[string]string, 2)
	for _, volName := range []string{rootVol, isoVol} {
		vol, err := client.pool.StorageVolCreateXML(
			fmt.Sprintf(`<volume type='file'><name>%s</name><capacity unit='bytes'>4096</capacity>`+
				`<target><format type='qcow2'/></target></volume>`, volName), 0)
		require.NoError(t, err)
		path, err := vol.GetPath()
		require.NoError(t, err)
		require.NoError(t, vol.Free())
		paths[volName] = path
	}

	domainXML := fmt.Sprintf(`<domain type='test'><name>%s</name><uuid>%s</uuid>`+
		`<memory>65536</memory><vcpu>1</vcpu><os><type>hvm</type></os><devices>`+
		`<disk type='file' device='disk'><driver name='qemu' type='qcow2'/>`+
		`<source file='%s'/><target dev='vda' bus='virtio'/></disk>`+
		`<disk type='file' device='cdrom'><driver name='qemu' type='raw'/>`+
		`<source file='%s'/><target dev='sda' bus='sata'/><readonly/></disk>`+
		`</devices></domain>`, name, uuid, paths[rootVol], paths[isoVol])

	dom, err := client.connection.DomainDefineXML(domainXML)
	require.NoError(t, err)
	defer func() { _ = dom.Free() }()
	require.NoError(t, dom.Create())

	return rootVol, isoVol
}

// TestDeleteDomainRemovesVolumes verifies DeleteDomain removes the domain and
// its volumes even when the caller's context is already canceled, as happens
// when the DestroySandbox gRPC request is closed first.
func TestDeleteDomainRemovesVolumes(t *testing.T) {
	tests := []struct {
		name   string
		uuid   string
		cancel bool
	}{
		// Control: a failure of the canceled case can only come from context handling.
		{name: "live context", uuid: "aaaaaaaa-0000-4000-8000-000000000001", cancel: false},
		{name: "canceled context", uuid: "aaaaaaaa-0000-4000-8000-000000000002", cancel: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestDriverClient(t)
			domName := "testdriver-delete-" + tc.uuid[len(tc.uuid)-1:]
			rootVol, isoVol := defineActiveDomainWithVolumes(t, client, domName, tc.uuid)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				cancel()
			}

			require.NoError(t, DeleteDomain(ctx, client, tc.uuid))

			_, lookupErr := client.connection.LookupDomainByName(domName)
			assert.True(t, isLibvirtErrorCode(lookupErr, libvirt.ERR_NO_DOMAIN), "domain must be removed, got: %v", lookupErr)
			for _, volName := range []string{rootVol, isoVol} {
				exists, existsErr := volumeExists(client, volName)
				require.NoError(t, existsErr)
				assert.False(t, exists, "volume %s must be removed", volName)
			}
		})
	}
}
