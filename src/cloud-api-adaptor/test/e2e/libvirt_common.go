//go:build libvirt && cgo

// (C) Copyright Confidential Containers Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"libvirt.org/go/libvirt"
	"sigs.k8s.io/e2e-framework/klient/wait"
)

var podVMVolumeSuffixes = []string{"-root.qcow2", "-cloudinit.iso"}

// LibvirtAssert implements the CloudAssert interface for Libvirt.
type LibvirtAssert struct {
	conn    libvirt.Connect
	timeout time.Duration
}

func NewLibvirtAssert() (*LibvirtAssert, error) {
	return NewLibvirtAssertWithURI("qemu:///system")
}

func NewLibvirtAssertWithURI(uri string) (*LibvirtAssert, error) {
	conn, err := libvirt.NewConnect(uri)
	if err != nil {
		return nil, err
	}
	return &LibvirtAssert{conn: *conn, timeout: 1 * time.Minute}, nil
}

func (l *LibvirtAssert) SetTimeout(timeout time.Duration) *LibvirtAssert {
	l.timeout = timeout
	return l
}

func (l LibvirtAssert) DefaultTimeout() time.Duration {
	if l.timeout == 0 {
		return 1 * time.Minute
	}
	return l.timeout
}

func (l LibvirtAssert) HasPodVM(t *testing.T, podvmName string) {

	// Wait for the PodVM to be created for 30 seconds
	dom, err := l.conn.LookupDomainByName(podvmName)
	for range 10 {
		if err == nil {
			return
		}
		dom, err = l.conn.LookupDomainByName(podvmName)
		time.Sleep(3 * time.Second)
	}

	if dom == nil {
		t.Error("PodVM was not created")
	}
}

// VerifyPodVMDeleted asserts that the PodVM domain and its root and cloud-init
// volumes no longer exist.
func (l LibvirtAssert) VerifyPodVMDeleted(t *testing.T, podvmName string) {
	t.Helper()

	var leaked []string
	err := wait.For(func(ctx context.Context) (bool, error) {
		var pollErr error
		leaked, pollErr = l.leakedPodVMResources(podvmName)
		if pollErr != nil {
			return false, pollErr
		}
		return len(leaked) == 0, nil
	}, wait.WithInterval(podVMCleanupPollInterval), wait.WithTimeout(podVMCleanupTimeout))

	if err != nil {
		if len(leaked) > 0 {
			t.Errorf("PodVM %s was not fully cleaned up within %s, leaked: %s",
				podvmName, podVMCleanupTimeout, strings.Join(leaked, ", "))
		} else {
			t.Errorf("checking cleanup of PodVM %s: %v", podvmName, err)
		}
		return
	}
	t.Logf("PodVM %s and its volumes have been removed", podvmName)
}

// leakedPodVMResources returns the domain and volumes that still exist for
// podvmName, checking every active storage pool.
func (l LibvirtAssert) leakedPodVMResources(podvmName string) ([]string, error) {
	var leaked []string

	dom, err := l.conn.LookupDomainByName(podvmName)
	switch {
	case err == nil:
		leaked = append(leaked, "domain "+podvmName)
		_ = dom.Free()
	case !isLibvirtErrorCode(err, libvirt.ERR_NO_DOMAIN):
		return nil, fmt.Errorf("looking up domain %s: %w", podvmName, err)
	}

	pools, err := l.conn.ListAllStoragePools(libvirt.CONNECT_LIST_STORAGE_POOLS_ACTIVE)
	if err != nil {
		return nil, fmt.Errorf("listing storage pools: %w", err)
	}
	defer func() {
		for i := range pools {
			_ = pools[i].Free()
		}
	}()

	for i := range pools {
		vols, poolErr := leakedVolumesInPool(&pools[i], podvmName)
		if poolErr != nil {
			return nil, poolErr
		}
		leaked = append(leaked, vols...)
	}

	return leaked, nil
}

// leakedVolumesInPool returns the PodVM volumes that still exist in pool. The
// caller owns pool and is responsible for freeing it.
func leakedVolumesInPool(pool *libvirt.StoragePool, podvmName string) ([]string, error) {
	poolName, err := pool.GetName()
	if err != nil {
		return nil, fmt.Errorf("getting storage pool name: %w", err)
	}
	if err := pool.Refresh(0); err != nil {
		return nil, fmt.Errorf("refreshing storage pool %s: %w", poolName, err)
	}

	var leaked []string
	for _, suffix := range podVMVolumeSuffixes {
		volName := podvmName + suffix
		vol, err := pool.LookupStorageVolByName(volName)
		switch {
		case err == nil:
			leaked = append(leaked, fmt.Sprintf("volume %s (pool %s)", volName, poolName))
			_ = vol.Free()
		case !isLibvirtErrorCode(err, libvirt.ERR_NO_STORAGE_VOL):
			return nil, fmt.Errorf("looking up volume %s in pool %s: %w", volName, poolName, err)
		}
	}
	return leaked, nil
}

func isLibvirtErrorCode(err error, code libvirt.ErrorNumber) bool {
	var libvirtErr libvirt.Error
	return errors.As(err, &libvirtErr) && libvirtErr.Code == code
}

func (l LibvirtAssert) GetInstanceType(t *testing.T, podName string) (string, error) {
	// Get Instance Type of PodVM
	domains, err := l.conn.ListAllDomains(libvirt.CONNECT_LIST_DOMAINS_ACTIVE)
	if err != nil {
		t.Fatal(err)
	}
	// Get the CPU and Memory information of the matching PodVM
	for _, dom := range domains {
		name, _ := dom.GetName()
		// PodVM name is podvm-POD_NAME-SANDBOX_ID
		if strings.HasPrefix(name, strings.Join([]string{"podvm", podName, ""}, "-")) {
			info, _ := dom.GetInfo()
			mem := (uint)(info.MaxMem / 1024)
			cpuStr := strconv.FormatUint(uint64(info.NrVirtCpu), 10)
			memStr := strconv.FormatUint(uint64(mem), 10)
			return cpuStr + "x" + memStr, nil
		}
	}

	// It didn't find the PodVM if it reached here.
	t.Error("PodVM was not created")
	return "", nil
}

func CreateInstanceProfileFromCPUMemory(cpu uint, memory uint) string {
	cpuStr := strconv.FormatUint(uint64(cpu), 10)
	memStr := strconv.FormatUint(uint64(memory), 10)
	return cpuStr + "x" + memStr
}
