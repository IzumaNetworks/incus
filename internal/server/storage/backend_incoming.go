package storage

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/storage/drivers"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/util"
)

// An instance import or migration receive fills a new volume before the transfer is complete. A
// marker file under VarPath("storage-incoming") covers that window, so the next import or receive
// of the same instance into the same pool can tell a volume an interrupted transfer left behind
// from a volume that belongs to a recorded instance or awaits `incus admin recover`.

// incomingMarkerPath returns the marker path of an incoming volume of this pool.
func (b *backend) incomingMarkerPath(volStorageName string) string {
	return internalUtil.VarPath("storage-incoming", fmt.Sprintf("%s_%s", b.name, volStorageName))
}

// markIncomingInstance reclaims what an interrupted transfer of the same instance volume left
// behind, then writes this transfer's marker and returns its path. dropRecords also deletes this
// member's volume database records: a migration receive creates them before the transfer.
func (b *backend) markIncomingInstance(vol drivers.Volume, instanceType instancetype.Type, projectName string, instanceName string, volType drivers.VolumeType, dropRecords bool, op *operations.Operation) (string, error) {
	marker := b.incomingMarkerPath(vol.Name())

	if util.PathExists(marker) {
		err := b.reclaimIncomingInstance(vol, instanceType, projectName, instanceName, volType, dropRecords, op)
		if err != nil {
			return "", fmt.Errorf("Failed reclaiming the volume of an interrupted transfer: %w", err)
		}
	}

	err := os.MkdirAll(filepath.Dir(marker), 0o700)
	if err != nil {
		return "", err
	}

	err = os.WriteFile(marker, []byte(instanceName+"\n"), 0o600)
	if err != nil {
		return "", err
	}

	return marker, nil
}

// reclaimIncomingInstance deletes the volume and snapshot volumes of an interrupted transfer.
// Without dropRecords, a volume with a database record belongs to a finished import and stays.
func (b *backend) reclaimIncomingInstance(vol drivers.Volume, instanceType instancetype.Type, projectName string, instanceName string, volType drivers.VolumeType, dropRecords bool, op *operations.Operation) error {
	marker := b.incomingMarkerPath(vol.Name())

	_, err := VolumeDBGet(b, projectName, instanceName, volType)
	if err != nil && !response.IsNotFoundError(err) {
		return err
	}

	if err == nil {
		if !dropRecords {
			return os.Remove(marker)
		}

		snapshots, err := VolumeDBSnapshotsGet(b, projectName, instanceName, volType)
		if err != nil {
			return err
		}

		for _, snapshot := range snapshots {
			err = VolumeDBDelete(b, projectName, snapshot.Name, volType)
			if err != nil {
				return err
			}
		}

		err = VolumeDBDelete(b, projectName, instanceName, volType)
		if err != nil {
			return err
		}
	}

	driver := drivers.WithoutVolumeRecords(b.driver)

	exists, err := driver.HasVolume(vol)
	if err != nil {
		return err
	}

	if exists {
		snapshots, err := driver.VolumeSnapshots(vol, op)
		if err != nil {
			return err
		}

		for _, snapName := range snapshots {
			snapVol, err := vol.NewSnapshot(snapName)
			if err != nil {
				return err
			}

			err = driver.DeleteVolumeSnapshot(snapVol, op)
			if err != nil {
				return err
			}
		}

		err = driver.DeleteVolume(vol, op)
		if err != nil {
			return err
		}
	}

	_ = b.removeInstanceSymlink(instanceType, projectName, instanceName)
	_ = b.removeInstanceSnapshotSymlinkIfUnused(instanceType, projectName, instanceName)

	logger.Warn("Reclaimed the volume of an interrupted instance transfer", logger.Ctx{"pool": b.name, "project": projectName, "instance": instanceName, "volumeFound": exists})

	return os.Remove(marker)
}
