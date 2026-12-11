//go:build cgo

// (C) Copyright Confidential Containers Contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"

	retry "github.com/avast/retry-go/v4"
	libvirt "libvirt.org/go/libvirt"
	libvirtxml "libvirt.org/go/libvirtxml"
)

const (
	// architecture value for the s390x architecture
	archS390x = "s390x"
	// architecture value for aarch64/arm64
	archAArch64 = "aarch64"
	// architecture value for x86_64
	archX86_64 = "x86_64"
	// hvm indicates that the OS is one designed to run on bare metal, so requires full virtualization.
	typeHardwareVirtualMachine = "hvm"
	// The amount of retries to get the domain IP addresses
	GetDomainIPsRetries = 20
	// The sleep time between retries to get the domain IP addresses
	GetDomainIPsSleep = time.Second * 3

	// cpuModeHostModel asks libvirt to select the closest named CPU model that
	// the host supports and expose its full feature set to the guest.
	cpuModeHostModel = "host-model"

	// cpuModeHostPassthrough exposes the exact host CPU to the guest with no
	// model abstraction.
	cpuModeHostPassthrough = "host-passthrough"

	// csiDataDiskSerialPrefix tags CSI data disks in the domain XML.
	// Each disk gets a unique serial (caa-csi-0, caa-csi-1, ...) so the
	// guest can identify them via /dev/disk/by-id/virtio-caa-csi-<N>.
	csiDataDiskSerialPrefix = "caa-csi-"

	// defaultCleanupTimeout bounds volume cleanup that must outlive the
	// caller's context. It matches waitTimeout.
	defaultCleanupTimeout = 5 * time.Minute
)

// newCleanupContext ignores cancellation of ctx so cleanup survives a closed
// gRPC request.
func newCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), defaultCleanupTimeout)
}

// validateCPUSet validates the CPUSet format.
func validateCPUSet(cpuset string) error {
	if cpuset == "" {
		return nil // Empty is valid (no pinning)
	}

	// CPUSet format: comma-separated list of CPU numbers or ranges
	// Valid examples: "0,2,4,6", "0-3", "0,2,4-7,10"
	// Invalid examples: "ABC", "0-", "-3", "0,a,2"
	cpusetRegex := regexp.MustCompile(`^(\d+(-\d+)?)(,\d+(-\d+)?)*$`)
	if !cpusetRegex.MatchString(cpuset) {
		return fmt.Errorf("invalid CPUSet format: %s (expected format: comma-separated CPU numbers or ranges, e.g., '0,2,4,6' or '0-3')", cpuset)
	}

	return nil
}

type domainConfig struct {
	name        string
	cpu         uint
	mem         uint
	networkName string
	bootDisk    string
	cidataDisk  string
	dataDisks   []string
}

// createCloudInitISO creates an ISO file with a userdata and a metadata file. The ISO image will be created in-memory since it is small
func createCloudInitISO(v *vmConfig) ([]byte, error) {
	logger.Println("Create cloudInit iso")

	userData := v.userData
	metaData := fmt.Sprintf("local-hostname: %s", v.name)

	return createCloudInit([]byte(userData), []byte(metaData))
}

func uploadIso(ctx context.Context, isoData []byte, isoVolName string, libvirtClient *libvirtClient) (string, error) {

	logger.Printf("Uploading iso file: %s\n", isoVolName)
	volumeDef := newDefVolume(isoVolName)

	img, err := newImageFromBytes(isoData)
	if err != nil {
		return "", err
	}

	size, err := img.size()
	if err != nil {
		return "", err
	}

	volumeDef.Capacity.Unit = "B"
	volumeDef.Capacity.Value = size
	volumeDef.Target.Format.Type = "raw"

	return uploadVolume(ctx, libvirtClient, volumeDef, img)

}

func getGuestForArchType(caps *libvirtxml.Caps, arch string, ostype string) (*libvirtxml.CapsGuest, error) {
	for _, guest := range caps.Guests {
		if guest.Arch.Name == arch && guest.OSType == ostype {
			return &guest, nil
		}
	}
	return nil, fmt.Errorf("could not find any guests for architecture type %s/%s", ostype, arch)
}

// getHostCapabilities returns the host capabilities as a struct
func getHostCapabilities(conn *libvirt.Connect) (*libvirtxml.Caps, error) {
	capsXML, err := conn.GetCapabilities()
	if err != nil {
		return nil, fmt.Errorf("unable to get capabilities, cause: %w", err)
	}

	caps := &libvirtxml.Caps{}
	err = xml.Unmarshal([]byte(capsXML), caps)
	if err != nil {
		return nil, fmt.Errorf("unable to unmarshal capabilities, cause: %w", err)
	}

	return caps, nil
}

// lookupMachine finds the machine name from the set of available machines
func lookupMachine(machines []libvirtxml.CapsGuestMachine, targetmachine string) string {
	for _, machine := range machines {
		if machine.Name == targetmachine {
			if machine.Canonical != "" {
				return machine.Canonical
			}
			return machine.Name
		}
	}
	return ""
}

// getCanonicalMachineName returns the default (canonical) name of the guest machine based on capabilities
// this is equivalent to doing a `virsh capabilities` and then looking at the `machine` configuration, e.g. `<machine canonical='s390-ccw-virtio-rhel9.0.0' maxCpus='248'>s390-ccw-virtio</machine>`
func getCanonicalMachineName(caps *libvirtxml.Caps, arch string, virttype string, targetmachine string) (string, error) {
	guest, err := getGuestForArchType(caps, arch, virttype)
	if err != nil {
		return "", err
	}

	name := lookupMachine(guest.Arch.Machines, targetmachine)
	if name != "" {
		return name, nil
	}

	for _, domain := range guest.Arch.Domains {
		name := lookupMachine(domain.Machines, targetmachine)
		if name != "" {
			return name, nil
		}
	}

	return "", fmt.Errorf("cannot find machine type %s for %s/%s in %v", targetmachine, virttype, arch, caps)
}

// dataDisksToVirtio builds virtio disk elements for CSI data volumes.
// startDev is the first device letter to use (e.g. 'c' produces vdc, vdd, ...).
// When enableIOMMU is true the driver sets iommu=on, matching other virtio
// devices on s390x/aarch64.
func dataDisksToVirtio(paths []string, startDev byte, enableIOMMU bool) []libvirtxml.DomainDisk {
	maxDisks := int('z') - int(startDev) + 1
	if len(paths) > maxDisks {
		logger.Printf("WARNING: %d CSI data disks requested but only %d virtio slots available (vd%c-vdz), capping", len(paths), maxDisks, startDev)
		paths = paths[:maxDisks]
	}
	var disks []libvirtxml.DomainDisk
	for i, path := range paths {
		dev := fmt.Sprintf("vd%c", startDev+byte(i))
		driver := &libvirtxml.DomainDiskDriver{Name: "qemu", Type: "raw"}
		if enableIOMMU {
			driver.IOMMU = "on"
		}
		disks = append(disks, libvirtxml.DomainDisk{
			Device: "disk",
			Driver: driver,
			Source: &libvirtxml.DomainDiskSource{
				File: &libvirtxml.DomainDiskSourceFile{File: path},
			},
			Target: &libvirtxml.DomainDiskTarget{Dev: dev, Bus: "virtio"},
			Serial: fmt.Sprintf("%s%d", csiDataDiskSerialPrefix, i),
		})
	}
	return disks
}

func createDomainXMLs390x(client *libvirtClient, cfg *domainConfig, vm *vmConfig) (*libvirtxml.Domain, error) {

	guest, err := getGuestForArchType(client.caps, archS390x, typeHardwareVirtualMachine)
	if err != nil {
		return nil, err
	}

	canonicalmachine, err := getCanonicalMachineName(client.caps, archS390x, typeHardwareVirtualMachine, "s390-ccw-virtio")
	if err != nil {
		return nil, err
	}

	bootDisk := libvirtxml.DomainDisk{
		Device: "disk",
		Target: &libvirtxml.DomainDiskTarget{
			Dev: "vda",
			Bus: "virtio",
		},
		Driver: &libvirtxml.DomainDiskDriver{
			Name:  "qemu",
			Type:  "qcow2",
			IOMMU: "on",
		},
		Source: &libvirtxml.DomainDiskSource{
			File: &libvirtxml.DomainDiskSourceFile{
				File: cfg.bootDisk,
			},
		},
		Boot: &libvirtxml.DomainDeviceBoot{
			Order: 1,
		},
	}

	cloudInitDisk := libvirtxml.DomainDisk{
		Device: "disk",
		Target: &libvirtxml.DomainDiskTarget{
			Dev: "vdb",
			Bus: "virtio",
		},
		Driver: &libvirtxml.DomainDiskDriver{
			Name:  "qemu",
			Type:  "raw",
			IOMMU: "on",
		},
		Source: &libvirtxml.DomainDiskSource{
			File: &libvirtxml.DomainDiskSourceFile{
				File: cfg.cidataDisk,
			},
		},
	}

	domain := &libvirtxml.Domain{
		Type:        "kvm",
		Name:        cfg.name,
		Description: "This Virtual Machine is the peer-pod VM",
		OS: &libvirtxml.DomainOS{
			Type: &libvirtxml.DomainOSType{
				Type:    typeHardwareVirtualMachine,
				Arch:    archS390x,
				Machine: canonicalmachine,
			},
		},
		Metadata: &libvirtxml.DomainMetadata{},
		Memory: &libvirtxml.DomainMemory{
			Value: cfg.mem, Unit: "MiB",
		},
		CurrentMemory: &libvirtxml.DomainCurrentMemory{
			Value: cfg.mem, Unit: "MiB",
		},
		VCPU: &libvirtxml.DomainVCPU{
			Value:  cfg.cpu,
			CPUSet: vm.cpuset,
		},
		CPU: &libvirtxml.DomainCPU{Mode: cpuModeHostModel},
		Clock: &libvirtxml.DomainClock{
			Offset: "utc",
		},
		Devices: &libvirtxml.DomainDeviceList{
			Disks: []libvirtxml.DomainDisk{
				bootDisk,
				cloudInitDisk,
			},
			Emulator: guest.Arch.Emulator,
			MemBalloon: &libvirtxml.DomainMemBalloon{
				Model: "virtio",
				Driver: &libvirtxml.DomainMemBalloonDriver{
					IOMMU: "on",
				},
			},
			RNGs: []libvirtxml.DomainRNG{
				{
					Model: "virtio",
					Backend: &libvirtxml.DomainRNGBackend{
						Random: &libvirtxml.DomainRNGBackendRandom{Device: "/dev/urandom"},
					},
				},
			},
			Consoles: []libvirtxml.DomainConsole{
				{
					Source: &libvirtxml.DomainChardevSource{
						Pty: &libvirtxml.DomainChardevSourcePty{},
					},
					Target: &libvirtxml.DomainConsoleTarget{
						Type: "sclp",
					},
				},
			},
			Interfaces: []libvirtxml.DomainInterface{
				{
					Model: &libvirtxml.DomainInterfaceModel{
						Type: "virtio",
					},
					Source: &libvirtxml.DomainInterfaceSource{
						Network: &libvirtxml.DomainInterfaceSourceNetwork{
							Network: cfg.networkName,
						},
					},
					Driver: &libvirtxml.DomainInterfaceDriver{
						IOMMU: "on",
					},
				},
			},
		},
	}

	// s390x: boot=vda, cidata=vdb — data disks start at vdc
	domain.Devices.Disks = append(domain.Devices.Disks, dataDisksToVirtio(cfg.dataDisks, 'c', true)...)

	switch vm.launchSecurityType {
	case S390PV:
		domain.LaunchSecurity = &libvirtxml.DomainLaunchSecurity{
			S390PV: &libvirtxml.DomainLaunchSecurityS390PV{},
		}
		return domain, nil
	case NoLaunchSecurity:
		return domain, nil
	default:
		return nil, fmt.Errorf("launch security type %s is not supported for s390x", vm.launchSecurityType)
	}
}

func createDomainXMLx86_64(client *libvirtClient, cfg *domainConfig, vm *vmConfig) (*libvirtxml.Domain, error) {

	var diskControllerAddr uint = 0
	domain := &libvirtxml.Domain{
		Type:        "kvm",
		Name:        cfg.name,
		Description: "This Virtual Machine is the peer-pod VM",
		Memory:      &libvirtxml.DomainMemory{Value: cfg.mem, Unit: "MiB", DumpCore: "on"},
		VCPU:        &libvirtxml.DomainVCPU{Value: cfg.cpu, CPUSet: vm.cpuset},
		OS: &libvirtxml.DomainOS{
			Type: &libvirtxml.DomainOSType{Arch: archX86_64, Type: typeHardwareVirtualMachine},
		},
		// For Hot-Plug Feature.
		Features: &libvirtxml.DomainFeatureList{
			ACPI:   &libvirtxml.DomainFeature{},
			APIC:   &libvirtxml.DomainFeatureAPIC{},
			VMPort: &libvirtxml.DomainFeatureState{State: "off"},
		},
		CPU:      &libvirtxml.DomainCPU{Mode: cpuModeHostModel},
		OnReboot: "restart",
		Devices: &libvirtxml.DomainDeviceList{
			// Disks.
			Disks: []libvirtxml.DomainDisk{
				{
					Device: "disk",
					Driver: &libvirtxml.DomainDiskDriver{Type: "qcow2"},
					Source: &libvirtxml.DomainDiskSource{
						File: &libvirtxml.DomainDiskSourceFile{
							File: cfg.bootDisk}},
					Target: &libvirtxml.DomainDiskTarget{
						Dev: "sda", Bus: "sata"},
					Boot: &libvirtxml.DomainDeviceBoot{Order: 1},
					Address: &libvirtxml.DomainAddress{
						Drive: &libvirtxml.DomainAddressDrive{
							Controller: &diskControllerAddr, Bus: &diskControllerAddr, Target: &diskControllerAddr, Unit: &diskControllerAddr}},
				},
				{
					Device: "cdrom",
					Driver: &libvirtxml.DomainDiskDriver{Name: "qemu", Type: "raw"},
					Source: &libvirtxml.DomainDiskSource{
						File: &libvirtxml.DomainDiskSourceFile{File: cfg.cidataDisk},
					},
					Target:   &libvirtxml.DomainDiskTarget{Dev: "hda", Bus: "ide"},
					ReadOnly: &libvirtxml.DomainDiskReadOnly{},
					Address: &libvirtxml.DomainAddress{
						Drive: &libvirtxml.DomainAddressDrive{
							Controller: &diskControllerAddr, Bus: &diskControllerAddr, Target: &diskControllerAddr, Unit: &diskControllerAddr}},
				},
			},
			// Network Interfaces.
			Interfaces: []libvirtxml.DomainInterface{
				{
					Source: &libvirtxml.DomainInterfaceSource{Network: &libvirtxml.DomainInterfaceSourceNetwork{Network: cfg.networkName}},
					Model:  &libvirtxml.DomainInterfaceModel{Type: "virtio"},
				},
			},
			// Serial Console Devices.
			Consoles: []libvirtxml.DomainConsole{
				{
					Target: &libvirtxml.DomainConsoleTarget{Type: "serial"},
				},
			},
		},
	}

	if vm.firmware != "" {
		domain.OS.Loader = &libvirtxml.DomainLoader{
			Path:     vm.firmware,
			Readonly: "yes",
			Type:     "pflash",
		}

		domain.OS.Firmware = "efi"

		// TODO - IDE seems to only work with packer builds and sata only with mkosi,
		// so we temporarily use the firmware being non-blank to assume this is mkosi
		cidataDiskIndex := 1
		var cidataDiskAddr uint = 1
		domain.Devices.Disks[cidataDiskIndex].Target.Bus = "sata"
		domain.Devices.Disks[cidataDiskIndex].Target.Dev = "sdb"
		domain.Devices.Disks[cidataDiskIndex].Address.Drive.Unit = &cidataDiskAddr
	}

	// x86_64: boot=sda (sata), cidata=hda/sdb (ide/sata) — no virtio conflict
	domain.Devices.Disks = append(domain.Devices.Disks, dataDisksToVirtio(cfg.dataDisks, 'b', false)...)

	switch l := vm.launchSecurityType; l {
	case NoLaunchSecurity:
		return domain, nil
	default:
		return nil, fmt.Errorf("launch Security type is not supported for this domain: %s", l)
	}

}

func createDomainXMLaarch64(client *libvirtClient, cfg *domainConfig, vm *vmConfig) (*libvirtxml.Domain, error) {

	guest, err := getGuestForArchType(client.caps, archAArch64, typeHardwareVirtualMachine)
	if err != nil {
		return nil, err
	}
	canonicalmachine, err := getCanonicalMachineName(client.caps, archAArch64, typeHardwareVirtualMachine, "virt")
	if err != nil {
		return nil, err
	}

	bootDisk := libvirtxml.DomainDisk{
		Device: "disk",
		Target: &libvirtxml.DomainDiskTarget{
			Dev: "vda",
			Bus: "virtio",
		},
		Driver: &libvirtxml.DomainDiskDriver{
			Name: "qemu",
			Type: "qcow2",
			// only for virtio device
			IOMMU: "on",
		},
		Source: &libvirtxml.DomainDiskSource{
			File: &libvirtxml.DomainDiskSourceFile{
				File: cfg.bootDisk,
			},
		},
		Boot: &libvirtxml.DomainDeviceBoot{
			Order: 1,
		},
	}
	cloudInitDisk := libvirtxml.DomainDisk{
		Device: "cdrom",
		Target: &libvirtxml.DomainDiskTarget{
			// logical dev name, just a hint
			Dev: "sda",
			Bus: "scsi",
		},
		Driver: &libvirtxml.DomainDiskDriver{
			Name: "qemu",
			Type: "raw",
		},
		Source: &libvirtxml.DomainDiskSource{
			File: &libvirtxml.DomainDiskSourceFile{
				File: cfg.cidataDisk,
			},
		},
		ReadOnly: &libvirtxml.DomainDiskReadOnly{},
	}

	domain := &libvirtxml.Domain{
		Type:        "kvm",
		Name:        cfg.name,
		Description: "This Virtual Machine is the peer-pod VM",
		OS: &libvirtxml.DomainOS{
			Type: &libvirtxml.DomainOSType{
				Type:    typeHardwareVirtualMachine,
				Arch:    archAArch64,
				Machine: canonicalmachine,
			},
			// firmware autoselection since libvirt v5.2.0
			// https://libvirt.org/formatdomain.html#bios-bootloader
			Firmware: "efi",
		},
		Memory: &libvirtxml.DomainMemory{Value: cfg.mem, Unit: "MiB"},
		VCPU:   &libvirtxml.DomainVCPU{Value: cfg.cpu, CPUSet: vm.cpuset},
		CPU:    &libvirtxml.DomainCPU{Mode: cpuModeHostPassthrough},
		Devices: &libvirtxml.DomainDeviceList{
			Disks: []libvirtxml.DomainDisk{
				bootDisk,
				cloudInitDisk,
			},
			// scsi target device for readonly ROM device
			// virtio-scsi controller for better compatibility
			Controllers: []libvirtxml.DomainController{
				{
					Type:  "scsi",
					Model: "virtio-scsi",
				},
			},
			Emulator:   guest.Arch.Emulator,
			MemBalloon: &libvirtxml.DomainMemBalloon{Model: "virtio", Driver: &libvirtxml.DomainMemBalloonDriver{IOMMU: "on"}},
			Interfaces: []libvirtxml.DomainInterface{
				{
					Model: &libvirtxml.DomainInterfaceModel{
						Type: "virtio",
					},
					Source: &libvirtxml.DomainInterfaceSource{
						Network: &libvirtxml.DomainInterfaceSourceNetwork{
							Network: cfg.networkName,
						},
					},
					Driver: &libvirtxml.DomainInterfaceDriver{
						IOMMU: "on",
					},
				},
			},
			Consoles: []libvirtxml.DomainConsole{
				{
					Target: &libvirtxml.DomainConsoleTarget{Type: "serial"},
				},
			},
		},
	}

	// aarch64: boot=vda (virtio), cidata=sda (scsi) — data disks start at vdb
	domain.Devices.Disks = append(domain.Devices.Disks, dataDisksToVirtio(cfg.dataDisks, 'b', true)...)
	return domain, nil
}

// createDomainXML detects the machine type of the libvirt host and will return a libvirt XML for that machine type
func createDomainXML(client *libvirtClient, cfg *domainConfig, vm *vmConfig) (*libvirtxml.Domain, error) {
	switch client.nodeInfo.Model {
	case archS390x:
		return createDomainXMLs390x(client, cfg, vm)
	case archAArch64:
		return createDomainXMLaarch64(client, cfg, vm)
	default:
		return createDomainXMLx86_64(client, cfg, vm)
	}
}

// getDomainIPs get all IP addresses of all domain network interfaces
//
// Note that at the time this function is called the domain might
// not get IP addresses yet, so the list will be empty and none
// error is returned.
func getDomainIPs(dom *libvirt.Domain) ([]netip.Addr, error) {
	ips := []netip.Addr{}

	domIfList, err := dom.ListAllInterfaceAddresses(libvirt.DOMAIN_INTERFACE_ADDRESSES_SRC_LEASE)
	if err != nil {
		domName, _ := dom.GetName()
		return nil, fmt.Errorf("failed to get domain %s interfaces: %s", domName, err)
	}

	for _, domIf := range domIfList {
		for _, addr := range domIf.Addrs {
			parsedAddr, err := netip.ParseAddr(addr.Addr)
			if err != nil {
				return nil, fmt.Errorf("failed to parse address: %s", err)
			}
			ips = append(ips, parsedAddr)
		}
	}

	return ips, nil
}

// waitForDomainIPs polls getIPs until at least one IP is returned, retries are
// exhausted, or ctx is cancelled. Uses FixedDelay so the interval between
// retries is constant.
func waitForDomainIPs(ctx context.Context, getIPs func() ([]netip.Addr, error), retries uint, sleep time.Duration) ([]netip.Addr, error) {
	var ips []netip.Addr
	err := retry.Do(
		func() error {
			var err error
			ips, err = getIPs()
			if err != nil {
				// Something went completely wrong so it should return immediately
				return retry.Unrecoverable(fmt.Errorf("internal error on getting domain IPs: %w", err))
			}

			if len(ips) > 0 {
				return nil
			}
			return errors.New("domain has no IPs assigned yet")
		},
		retry.Context(ctx),
		retry.Attempts(retries),
		retry.Delay(sleep),
		retry.DelayType(retry.FixedDelay),
	)
	if err != nil {
		return nil, err
	}
	return ips, nil
}

// normalizeRootDiskSize returns size if non-zero, otherwise defaultRootDiskSize.
// Extracted so the defaulting logic can be unit-tested without a live libvirt
// connection.
func normalizeRootDiskSize(size uint64) uint64 {
	if size == 0 {
		return defaultRootDiskSize
	}
	return size
}

func CreateDomain(ctx context.Context, libvirtClient *libvirtClient, v *vmConfig) (result *createDomainOutput, err error) {

	v.rootDiskSize = normalizeRootDiskSize(v.rootDiskSize)

	logger.Printf("Checking if instance (%s) exists", v.name)
	domain, err := libvirtClient.connection.LookupDomainByName(v.name)
	if err == nil {
		// Domain already exists. Populate instanceID and ips so the caller
		// has a valid UUID for cleanup if anything goes wrong subsequently.
		defer freeDomain(domain, &err)
		uuid, uuidErr := domain.GetUUIDString()
		if uuidErr != nil {
			return nil, fmt.Errorf("existing domain UUID retrieval failed: %w", uuidErr)
		}
		v.instanceID = uuid
		// Use the same retry loop as the create path: a lease may not be
		// visible yet even though the domain is running.
		ips, ipsErr := waitForDomainIPs(ctx, func() ([]netip.Addr, error) {
			return getDomainIPs(domain)
		}, GetDomainIPsRetries, GetDomainIPsSleep)
		if ipsErr != nil {
			// Return the instance so the caller can clean up via DeleteInstance.
			logger.Printf("existing domain IP addresses not found (uuid=%s): %v", uuid, ipsErr)
			return &createDomainOutput{instance: v}, fmt.Errorf("existing domain (uuid=%s) IP addresses not found: %w", uuid, ipsErr)
		}
		v.ips = ips
		logger.Printf("Instance already exists (uuid=%s)", uuid)
		return &createDomainOutput{instance: v}, nil
	}
	if !isLibvirtErrorCode(err, libvirt.ERR_NO_DOMAIN) {
		return nil, fmt.Errorf("error checking instance: %w", err)
	}

	rootVolName := RootVolumeName(v.name)
	err = createVolume(ctx, rootVolName, v.rootDiskSize, v.volName, libvirtClient)
	if err != nil {
		return nil, fmt.Errorf("error in creating volume: %s", err)
	}
	domainOwnsVolumes := false
	defer func() {
		if !domainOwnsVolumes {
			cleanupCtx, cancel := newCleanupContext(ctx)
			defer cancel()
			if delErr := deleteVolume(cleanupCtx, libvirtClient, rootVolName); delErr != nil {
				logger.Printf("Warning: failed to clean up root volume %s: %v", rootVolName, delErr)
			}
		}
	}()

	cloudInitIso, err := createCloudInitISO(v)
	if err != nil {
		return nil, fmt.Errorf("error in creating cloud init ISO file, cause: %w", err)
	}

	isoVolName := CloudInitVolumeName(v.name)
	isoVolFile, err := uploadIso(ctx, cloudInitIso, isoVolName, libvirtClient)
	if err != nil {
		return nil, fmt.Errorf("error in uploading iso volume: %s", err)
	}
	defer func() {
		if !domainOwnsVolumes {
			cleanupCtx, cancel := newCleanupContext(ctx)
			defer cancel()
			if delErr := deleteVolume(cleanupCtx, libvirtClient, isoVolName); delErr != nil {
				logger.Printf("Warning: failed to clean up ISO volume %s: %v", isoVolName, delErr)
			}
		}
	}()

	rootVol, err := getVolume(libvirtClient, rootVolName)
	if err != nil {
		return nil, fmt.Errorf("error retrieving volume: %s", err)
	}

	rootVolFile, err := rootVol.GetPath()
	freeErr := rootVol.Free()
	if freeErr != nil {
		logger.Printf("Warning: failed to free root volume handle: %v", freeErr)
	}
	if err != nil {
		return nil, fmt.Errorf("error retrieving volume path: %s", err)
	}

	domainCfg := domainConfig{
		name:        v.name,
		cpu:         v.cpu,
		mem:         v.mem,
		networkName: libvirtClient.networkName,
		bootDisk:    rootVolFile,
		cidataDisk:  isoVolFile,
		dataDisks:   v.dataDisks,
	}

	domCfg, err := createDomainXML(libvirtClient, &domainCfg, v)
	if err != nil {
		return nil, fmt.Errorf("error building the libvirt XML, cause: %w", err)
	}

	logger.Printf("Create XML for '%s'", v.name)
	domXML, err := domCfg.Marshal()
	if err != nil {
		return nil, fmt.Errorf("failed to create domain xml: %s", err)
	}

	logger.Printf("Creating VM '%s'", v.name)
	dom, err := libvirtClient.connection.DomainDefineXML(domXML)
	if err != nil {
		return nil, fmt.Errorf("failed to define domain: %s", err)
	}
	defer func() {
		if freeErr := dom.Free(); freeErr != nil {
			logger.Printf("Warning: failed to free domain handle: %v", freeErr)
		}
	}()

	// Capture UUID before Create() so instanceID is available for cleanup even
	// if the domain starts but immediately crashes (e.g. corrupt backing image).
	uuid, err := dom.GetUUIDString()
	if err != nil {
		return nil, fmt.Errorf("failed to get domain UUID: %s", err)
	}
	v.instanceID = uuid
	logger.Printf("VM defined: name=%s, uuid=%s", v.name, uuid)

	// Start Domain.
	logger.Printf("Starting VM '%s'", v.name)
	if err = dom.Create(); err != nil {
		domainOwnsVolumes = true
		return &createDomainOutput{instance: v}, fmt.Errorf("failed to start VM: %s", err)
	}

	logger.Printf("VM started: name=%s, uuid=%s", v.name, uuid)

	// Wait for sometime for the IP to be visible
	ips, err := waitForDomainIPs(ctx, func() ([]netip.Addr, error) {
		return getDomainIPs(dom)
	}, GetDomainIPsRetries, GetDomainIPsSleep)
	if err != nil {
		logger.Printf("Unable to get IP addresses after %d retries (sleep time=%v): %s",
			GetDomainIPsRetries, GetDomainIPsSleep, err)
		domainOwnsVolumes = true
		return &createDomainOutput{
			instance: v,
		}, fmt.Errorf("domain (uuid=%s) IP addresses not found: %w", uuid, err)
	}

	v.ips = ips
	domainOwnsVolumes = true
	logger.Printf("Instance created successfully")
	return &createDomainOutput{
		instance: v,
	}, nil
}

// isLibvirtErrorCode reports whether err wraps a libvirt.Error whose code is one of codes.
func isLibvirtErrorCode(err error, codes ...libvirt.ErrorNumber) bool {
	var libvirtErr libvirt.Error
	if !errors.As(err, &libvirtErr) {
		return false
	}
	for _, code := range codes {
		if libvirtErr.Code == code {
			return true
		}
	}
	return false
}

// DeleteDomain is safe to retry: a domain or volume that is already gone is
// treated as success.
func DeleteDomain(ctx context.Context, libvirtClient *libvirtClient, domainUUID string) (err error) {

	cleanupCtx, cancel := newCleanupContext(ctx)
	defer cancel()

	logger.Printf("Deleting instance (uuid: %s)", domainUUID)

	// Look up domain by UUID.
	domain, err := libvirtClient.connection.LookupDomainByUUIDString(domainUUID)
	if err != nil {
		if isLibvirtErrorCode(err, libvirt.ERR_NO_DOMAIN) {
			logger.Printf("Instance (uuid: %s) does not exist, nothing to delete", domainUUID)
			return nil
		}
		logger.Printf("Error retrieving libvirt domain by UUID %s: %v", domainUUID, err)
		return fmt.Errorf("failed to lookup domain by UUID: %w", err)
	}

	defer freeDomain(domain, &err)

	// Stop domain if active, then remove storage and undefine
	active, err := domain.IsActive()
	if err != nil {
		logger.Printf("Couldn't get info about domain: %s", err)
		return err
	}

	if active {
		if err = domain.Destroy(); err != nil {
			logger.Printf("Couldn't destroy libvirt domain: %s", err)
			return err
		}
	}

	var cleanupErrs []string

	domainXMLDesc, err := domain.GetXMLDesc(0)
	if err != nil {
		logger.Printf("Error retrieving libvirt domain XML description: %s", err)
		cleanupErrs = append(cleanupErrs, fmt.Sprintf("get domain XML: %v", err))
	} else {
		domainDef := libvirtxml.Domain{}
		if err = xml.Unmarshal([]byte(domainXMLDesc), &domainDef); err != nil {
			logger.Printf("Unable to get the domain XML: %s", err)
			cleanupErrs = append(cleanupErrs, fmt.Sprintf("unmarshal domain XML: %v", err))
		} else {
			logger.Printf("domainDef %v", domainDef.Devices.Disks)
			for _, diskPath := range getDeletableDiskPaths(&domainDef) {
				err = deleteVolumeByPath(cleanupCtx, libvirtClient, diskPath)
				if errors.Is(err, ErrVolumeNotFound) {
					logger.Printf("Volume (%s) is already gone", diskPath)
					continue
				}
				if err != nil {
					logger.Printf("Deleting volume (%s) returned error: %s", diskPath, err)
					cleanupErrs = append(cleanupErrs, fmt.Sprintf("delete volume %s: %v", diskPath, err))
				}
			}
		}
	}

	// Keep the domain defined if any volume could not be removed, so that
	// a retry can still discover the volumes from the domain definition.
	if len(cleanupErrs) > 0 {
		return errors.New(strings.Join(cleanupErrs, "; "))
	}

	// Undefine the domain
	if err := domain.UndefineFlags(libvirt.DOMAIN_UNDEFINE_NVRAM); err != nil {
		if isLibvirtErrorCode(err, libvirt.ERR_NO_SUPPORT, libvirt.ERR_INVALID_ARG) {
			logger.Printf("libvirt does not support undefine flags: will try again without flags")
			if err = domain.Undefine(); err != nil {
				logger.Printf("couldn't undefine libvirt domain: %v", err)
				cleanupErrs = append(cleanupErrs, fmt.Sprintf("undefine domain: %v", err))
			}
		} else {
			logger.Printf("couldn't undefine libvirt domain with flags: %v", err)
			cleanupErrs = append(cleanupErrs, fmt.Sprintf("undefine domain with flags: %v", err))
		}
	}

	if len(cleanupErrs) > 0 {
		return errors.New(strings.Join(cleanupErrs, "; "))
	}

	return nil
}

// isCSIDataDisk identifies disks added by dataDisksToVirtio via their serial prefix.
func isCSIDataDisk(disk libvirtxml.DomainDisk) bool {
	return strings.HasPrefix(disk.Serial, csiDataDiskSerialPrefix)
}

func getDeletableDiskPaths(domainDef *libvirtxml.Domain) []string {
	if domainDef == nil {
		return nil
	}

	paths := make([]string, 0, len(domainDef.Devices.Disks))
	for _, disk := range domainDef.Devices.Disks {
		if disk.Source == nil || disk.Source.File == nil || disk.Source.File.File == "" {
			continue
		}
		if isCSIDataDisk(disk) {
			continue
		}
		paths = append(paths, disk.Source.File.File)
	}

	return paths
}

func NewLibvirtClient(libvirtCfg Config) (*libvirtClient, error) {

	// Define Domain via XML created before.
	conn, err := libvirt.NewConnect(libvirtCfg.URI)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_, _ = conn.Close()
		}
	}()

	pool, err := conn.LookupStoragePoolByName(libvirtCfg.PoolName)
	if err != nil {
		return nil, fmt.Errorf("can't find storage pool %q: %v", libvirtCfg.PoolName, err)
	}
	defer func() {
		if err != nil {
			if freeErr := pool.Free(); freeErr != nil {
				logger.Printf("failed to free pool handle during constructor cleanup: %v", freeErr)
			}
		}
	}()

	node, err := conn.GetNodeInfo()
	if err != nil {
		return nil, fmt.Errorf("error retrieving node info: %w", err)
	}

	caps, err := getHostCapabilities(conn)
	if err != nil {
		return nil, err
	}

	logger.Println("Created libvirt connection")

	return &libvirtClient{
		connection:  conn,
		pool:        pool,
		poolName:    libvirtCfg.PoolName,
		networkName: libvirtCfg.NetworkName,
		nodeInfo:    node,
		caps:        caps,
	}, nil
}

// freeDomain releases the domain pointer. If the operation fail and the error
// context is nil then it gets updated, otherwise it preserve the pointer to
// keep any previous error reported.
func freeDomain(domain *libvirt.Domain, errCtx *error) {
	newErr := domain.Free()
	if newErr != nil && *errCtx == nil {
		*errCtx = newErr
	}
}

// GetLaunchSecurityType determines the launch security type from the node info
// already retrieved by the libvirt client, avoiding an extra connection.
// Currently only supports S390PV.
func GetLaunchSecurityType(client *libvirtClient) (LaunchSecurityType, error) {
	if client.nodeInfo == nil {
		return NoLaunchSecurity, fmt.Errorf("node info is not available in libvirt client")
	}

	switch client.nodeInfo.Model {
	case archS390x:
		return S390PV, nil
	default:
		return NoLaunchSecurity, nil
	}
}
