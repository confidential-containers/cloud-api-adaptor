//go:build cgo

// (C) Copyright Confidential Containers Contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

// Code copied from https://github.com/openshift/cluster-api-provider-libvirt

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"time"

	libvirt "libvirt.org/go/libvirt"
	libvirtxml "libvirt.org/go/libvirtxml"
)

// ErrVolumeNotFound is returned when a volume is not found
var ErrVolumeNotFound = errors.New("volume not found")

// RootVolumeName returns the name of the root disk volume for the given instance name.
func RootVolumeName(instanceName string) string {
	return instanceName + "-root.qcow2"
}

// CloudInitVolumeName returns the name of the cloud-init ISO volume for the given instance name.
func CloudInitVolumeName(instanceName string) string {
	return instanceName + "-cloudinit.iso"
}

var waitSleepInterval = 1 * time.Second

// waitTimeout time
var waitTimeout = 5 * time.Minute

// waitForSuccess calls f repeatedly until it returns nil,
// the context is cancelled, or waitTimeout elapses (whichever comes first).
func waitForSuccess(ctx context.Context, errorMessage string, f func() error) error {
	start := time.Now()

	timer := time.NewTimer(0)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%s: %w", errorMessage, err)
		}

		lastErr = f()
		if lastErr == nil {
			return nil
		}
		logger.Printf("%s. Re-trying.\n", lastErr)

		if time.Since(start) > waitTimeout {
			return fmt.Errorf("%s: %w", errorMessage, lastErr)
		}

		timer.Reset(waitSleepInterval)
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", errorMessage, ctx.Err())
		case <-timer.C:
		}
	}
}

func newDefVolume(name string) libvirtxml.StorageVolume {
	return libvirtxml.StorageVolume{
		Name: name,
		Target: &libvirtxml.StorageVolumeTarget{
			Format: &libvirtxml.StorageVolumeTargetFormat{
				Type: "qcow2",
			},
			Permissions: &libvirtxml.StorageVolumeTargetPermissions{
				Mode: "644",
			},
		},
		Capacity: &libvirtxml.StorageVolumeSize{
			Unit:  "bytes",
			Value: 1,
		},
	}
}

func newDefBackingStoreFromLibvirt(baseVolume *libvirt.StorageVol) (libvirtxml.StorageVolumeBackingStore, error) {
	baseVolumeDef, err := newDefVolumeFromLibvirt(baseVolume)
	if err != nil {
		return libvirtxml.StorageVolumeBackingStore{}, fmt.Errorf("could not get volume: %w", err)
	}
	baseVolPath, err := baseVolume.GetPath()
	if err != nil {
		return libvirtxml.StorageVolumeBackingStore{}, fmt.Errorf("could not get base image path: %w", err)
	}
	backingStoreDef := libvirtxml.StorageVolumeBackingStore{
		Path: baseVolPath,
		Format: &libvirtxml.StorageVolumeTargetFormat{
			Type: baseVolumeDef.Target.Format.Type,
		},
	}
	return backingStoreDef, nil
}

func newDefVolumeFromLibvirt(volume *libvirt.StorageVol) (libvirtxml.StorageVolume, error) {
	name, err := volume.GetName()
	if err != nil {
		return libvirtxml.StorageVolume{}, fmt.Errorf("could not get name for volume: %w", err)
	}
	volumeDefXML, err := volume.GetXMLDesc(0)
	if err != nil {
		return libvirtxml.StorageVolume{}, fmt.Errorf("could not get XML description for volume %s: %w", name, err)
	}
	volumeDef, err := newDefVolumeFromXML(volumeDefXML)
	if err != nil {
		return libvirtxml.StorageVolume{}, fmt.Errorf("could not get a volume definition from XML for %s: %w", name, err)
	}
	return volumeDef, nil
}

// Creates a volume definition from a XML
func newDefVolumeFromXML(s string) (libvirtxml.StorageVolume, error) {
	var volumeDef libvirtxml.StorageVolume
	err := xml.Unmarshal([]byte(s), &volumeDef)
	if err != nil {
		return libvirtxml.StorageVolume{}, err
	}
	return volumeDef, nil
}

func uploadVolume(ctx context.Context, libvirtClient *libvirtClient, volumeDef libvirtxml.StorageVolume, img image) (volumeKey string, err error) {

	// Refresh the pool of the volume so that libvirt knows it is
	// not longer in use.
	err = waitForSuccess(ctx, fmt.Sprintf("error refreshing pool %q for volume", libvirtClient.poolName), func() error {
		return libvirtClient.pool.Refresh(0)
	})
	if err != nil {
		return "", err
	}

	volumeDefXML, err := xml.Marshal(volumeDef)
	if err != nil {
		return "", fmt.Errorf("error serializing libvirt volume: %w", err)
	}
	// create the volume
	volume, err := libvirtClient.pool.StorageVolCreateXML(string(volumeDefXML), 0)
	if err != nil {
		return "", fmt.Errorf("error creating libvirt volume for device %s: %w", volumeDef.Name, err)
	}
	// Delete the volume on failure before freeing the handle (LIFO).
	// volume.Free() in freeVolume is safe to call on a deleted volume —
	// it only decrements the Go-side handle refcount.
	defer freeVolume(volume, &err)
	defer func() {
		if err != nil {
			if delErr := volume.Delete(0); delErr != nil {
				logger.Printf("failed to delete orphan volume %s during rollback: %v", volumeDef.Name, delErr)
			}
		}
	}()

	// upload ISO file
	err = img.importImage(newCopier(libvirtClient.connection, volume, volumeDef.Capacity.Value), volumeDef)
	if err != nil {
		return "", fmt.Errorf("error while uploading volume %s: %w", img.string(), err)
	}

	volumeKey, err = volume.GetKey()
	if err != nil {
		return "", fmt.Errorf("error retrieving volume key: %w", err)
	}
	logger.Printf("Volume ID: %s", volumeKey)
	return volumeKey, nil
}

func newCopier(conn *libvirt.Connect, volume *libvirt.StorageVol, size uint64) func(src io.Reader) error {
	copier := func(src io.Reader) (err error) {
		var bytesCopied int64

		stream, err := conn.NewStream(0)
		if err != nil {
			return err
		}

		defer func() {
			var newErr error
			if uint64(bytesCopied) != size {
				newErr = stream.Abort()
			} else {
				newErr = stream.Finish()
			}
			if newErr != nil && err == nil {
				err = newErr
			}
			newErr = stream.Free()
			if newErr != nil && err == nil {
				err = newErr
			}
		}()

		if err = volume.Upload(stream, 0, size, 0); err != nil {
			return err
		}

		sio := newStreamIO(*stream)

		bytesCopied, err = io.Copy(sio, src)
		if err != nil {
			return err
		}
		logger.Printf("%d bytes uploaded\n", bytesCopied)
		return nil
	}
	return copier
}

const bytesPerGiB = uint64(1024 * 1024 * 1024)

// volumeCapacityBytes returns the capacity in bytes to use for a new volume.
// It takes the larger of the requested size (converted from GiB) and the
// backing image's actual capacity.
//
// If volSizeGiB is smaller than the backing image, the backing image's size
// is used instead. This means operators cannot shrink below the base podvm
// image size — a value of e.g. 5 GiB on a 10 GiB backing image will
// silently produce a 10 GiB volume. This is intentional: a qcow2 overlay
// must always be at least as large as its backing store.
//
// Returns an error if the GiB→bytes conversion overflows uint64.
//
// Extracted as a pure function so the GiB→bytes conversion and the floor
// guard can be unit-tested independently of libvirt.
func volumeCapacityBytes(volSizeGiB, backingCapacityBytes uint64) (uint64, error) {
	hi, requested := bits.Mul64(volSizeGiB, bytesPerGiB)
	if hi != 0 {
		return 0, fmt.Errorf("root-disk-size %d GiB overflows uint64 when converted to bytes", volSizeGiB)
	}
	return max(requested, backingCapacityBytes), nil
}

// createVolume creates a qcow2 volume backed by baseVolName.
// volSizeGiB is the requested size in GiB; libvirt uses the larger of this
// value and the backing image's actual capacity.
func createVolume(ctx context.Context, volName string, volSizeGiB uint64, baseVolName string, libvirtClient *libvirtClient) (err error) {
	volumeDef := newDefVolume(volName)
	volumeDef.Target.Format.Type = "qcow2"

	baseVolume, err := getVolume(libvirtClient, baseVolName)

	if err != nil {
		return fmt.Errorf("can't retrieve volume %s: %w", baseVolName, err)
	}
	defer freeVolume(baseVolume, &err)

	var baseVolumeInfo *libvirt.StorageVolInfo
	baseVolumeInfo, err = baseVolume.GetInfo()
	if err != nil {
		return fmt.Errorf("can't retrieve volume info %s: %w", baseVolName, err)
	}

	capacityBytes, err := volumeCapacityBytes(volSizeGiB, baseVolumeInfo.Capacity)
	if err != nil {
		return fmt.Errorf("invalid volume size: %w", err)
	}
	volumeDef.Capacity.Value = capacityBytes

	backingStoreDef, err := newDefBackingStoreFromLibvirt(baseVolume)
	if err != nil {
		return fmt.Errorf("could not retrieve backing store %s: %w", baseVolName, err)
	}
	volumeDef.BackingStore = &backingStoreDef

	volumeDefXML, err := xml.Marshal(volumeDef)
	if err != nil {
		return fmt.Errorf("error serializing libvirt volume: %w", err)
	}

	// create the volume
	// Refresh the pool of the volume so that libvirt knows it is
	// not longer in use.
	err = waitForSuccess(ctx, fmt.Sprintf("error refreshing pool %q for volume", libvirtClient.poolName), func() error {
		return libvirtClient.pool.Refresh(0)
	})
	if err != nil {
		return err
	}

	volume, err := libvirtClient.pool.StorageVolCreateXML(string(volumeDefXML), 0)
	if err != nil {
		return fmt.Errorf("error creating libvirt volume: %w", err)
	}
	// Delete the volume on failure before freeing the handle (LIFO).
	// volume.Free() in freeVolume is safe to call on a deleted volume —
	// it only decrements the Go-side handle refcount.
	defer freeVolume(volume, &err)
	defer func() {
		if err != nil {
			if delErr := volume.Delete(0); delErr != nil {
				logger.Printf("failed to delete orphan volume %s during rollback: %v", volName, delErr)
			}
		}
	}()

	// we use the key as the id
	key, err := volume.GetKey()
	if err != nil {
		return fmt.Errorf("error retrieving volume key: %w", err)
	}

	logger.Printf("Uploaded volume key %s", key)
	return nil

}

func getVolume(libvirtClient *libvirtClient, volumeName string) (*libvirt.StorageVol, error) {
	// Check whether the storage volume exists. Its name needs to be
	// unique.
	volume, err := libvirtClient.pool.LookupStorageVolByName(volumeName)
	if err != nil {
		// Let's try by ID in case of older Installer
		volume, err = libvirtClient.connection.LookupStorageVolByKey(volumeName)
		if err != nil {
			return nil, err
		}
	}
	return volume, nil
}

// VolumeExists checks if a volume exists
func volumeExists(libvirtClient *libvirtClient, volumeName string) (exist bool, err error) {

	logger.Printf("Check if %s volume exists", volumeName)
	volume, err := getVolume(libvirtClient, volumeName)
	if err != nil {
		if isLibvirtErrorCode(err, libvirt.ERR_NO_STORAGE_VOL) {
			return false, nil
		}
		return false, err
	}
	defer freeVolume(volume, &err)

	return true, nil
}

func deleteVolumeByPath(ctx context.Context, libvirtClient *libvirtClient, path string) (err error) {

	// Get volume name from path

	volume, err := libvirtClient.connection.LookupStorageVolByPath(path)
	if err != nil {
		if isLibvirtErrorCode(err, libvirt.ERR_NO_STORAGE_VOL) {
			logger.Printf("volume %q does not exist", path)
			return ErrVolumeNotFound
		}
		logger.Printf("can't retrieve volume %q: %v", path, err)
		return err
	}

	defer freeVolume(volume, &err)

	// Get name
	name, err := volume.GetName()
	if err != nil {
		logger.Printf("Error retrieving volume name: %s", err)
		return err
	}

	return deleteVolume(ctx, libvirtClient, name)

}

func deleteVolume(ctx context.Context, libvirtClient *libvirtClient, name string) (err error) {
	exists, err := volumeExists(libvirtClient, name)
	if err != nil {
		logger.Printf("Unable to check if volume (%s) exists", name)
		return err
	}
	if !exists {
		logger.Printf("Volume %s does not exists", name)
		return ErrVolumeNotFound
	}
	logger.Printf("Deleting volume %s", name)

	volume, err := getVolume(libvirtClient, name)
	if err != nil {
		return fmt.Errorf("can't retrieve volume %s: %w", name, err)
	}
	defer freeVolume(volume, &err)

	// Refresh the pool of the volume so that libvirt knows it is
	// not longer in use.
	volPool, err := volume.LookupPoolByVolume()
	if err != nil {
		return fmt.Errorf("error retrieving pool for volume: %w", err)
	}
	defer func() {
		newErr := volPool.Free()
		if newErr != nil && err == nil {
			err = newErr
		}
	}()

	err = waitForSuccess(ctx, "error refreshing pool for volume", func() error {
		return volPool.Refresh(0)
	})
	if err != nil {
		return err
	}

	err = volume.Delete(0)
	if err != nil {
		return fmt.Errorf("can't delete volume %s: %w", name, err)
	}

	return nil
}

// freeVolume releases the volume pointer. If the operation fail and the error
// context is nil then it gets updated, otherwise it preserve the pointer to
// keep any previous error reported.
func freeVolume(volume *libvirt.StorageVol, errCtx *error) {
	newErr := volume.Free()
	if newErr != nil && *errCtx == nil {
		*errCtx = newErr
	}
}
