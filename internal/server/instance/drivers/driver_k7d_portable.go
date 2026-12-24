package drivers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/lxc/incus/v7/internal/instancewriter"
	"github.com/lxc/incus/v7/internal/server/apparmor"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/operationlock"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/state"
	storagePools "github.com/lxc/incus/v7/internal/server/storage"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/ioprogress"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/osarch"
	"github.com/lxc/incus/v7/shared/util"
)

// A k7d instance is whole in its Incus volume: the root disk (root.img) plus the boot files
// (boot/vmlinuz, boot/cmdline) and metadata.yaml in the volume's file system part. Snapshots,
// copies, backups and migration move both parts through the storage backend, so they carry the
// boot files with the disk. Publishing writes the boot files into the image's metadata tarball,
// which is where a k7d image carries them.

// k7dBootKeys are the volatile keys that describe one boot of the VM. They never travel to a
// restored, copied or imported instance.
var k7dBootKeys = []string{k7dKeyVMID, k7dKeyPaused, k7dKeyCID, k7dGroupTree, k7dGroupNode, k7dGroupIndex}

// k7dImageDriver is the requirements.vm_driver value of an image built for k7d.
const k7dImageDriver = "k7d"

// errK7dStateful refuses saved runtime state: k7d can't write a VM's memory and device state
// to a portable file, so snapshots, stops, copies and moves carry disk state only.
func errK7dStateful(what string) error {
	return errK7dUnsupported(what + " with saved runtime state (stateful)")
}

// clearBootKeys removes the volatile keys of a previous boot from an instance configuration.
func clearBootKeys(config map[string]string) {
	for _, key := range k7dBootKeys {
		delete(config, key)
	}
}

// Snapshot takes a disk snapshot of the instance. A running guest flushes its file systems
// first and the storage backend pauses the VM's vCPUs while it copies the disk.
func (d *k7d) Snapshot(name string, expiry time.Time, stateful bool) error {
	if stateful {
		return errK7dStateful("Snapshots")
	}

	if d.IsRunning() {
		err := d.agentSync(10 * time.Second)
		if err != nil {
			d.logger.Warn("Failed flushing guest file systems before snapshot", logger.Ctx{"err": err})
		}
	}

	return d.snapshotCommon(d, name, expiry, false)
}

// Restore restores the instance's disk, boot files and configuration from a snapshot.
func (d *k7d) Restore(source instance.Instance, stateful bool, diskOnly bool) error {
	if stateful || source.IsStateful() {
		return errK7dStateful("Snapshot restore")
	}

	op, err := operationlock.Create(d.Project().Name, d.Name(), d.op, operationlock.ActionRestore, false, false)
	if err != nil {
		return fmt.Errorf("Failed to create instance restore operation: %w", err)
	}

	defer op.Done(nil)

	wasRunning := d.IsRunning()
	if wasRunning {
		ephemeral := d.IsEphemeral()
		if ephemeral {
			// Keep the instance while it's stopped for the restore.
			args := d.updateArgs()
			args.Ephemeral = false

			err := d.Update(args, false)
			if err != nil {
				op.Done(err)
				return err
			}

			defer func() {
				args.Ephemeral = ephemeral
				_ = d.Update(args, false)
			}()
		}

		err := d.Stop(false)
		if err != nil {
			op.Done(err)
			return err
		}

		op, err = operationlock.Create(d.Project().Name, d.Name(), d.op, operationlock.ActionRestore, false, false)
		if err != nil {
			return fmt.Errorf("Failed to create instance restore operation: %w", err)
		}

		defer op.Done(nil)
	}

	ctxMap := logger.Ctx{"source": source.Name()}
	d.logger.Info("Restoring instance", ctxMap)

	pool, err := storagePools.LoadByInstance(d.state, d)
	if err != nil {
		op.Done(err)
		return err
	}

	err = pool.RestoreInstanceSnapshot(d, source, nil)
	if err != nil {
		op.Done(err)
		return err
	}

	if !diskOnly {
		// The snapshot's configuration may name the VM of the boot it was taken in.
		config := maps.Clone(source.LocalConfig())
		clearBootKeys(config)

		err = d.Update(db.InstanceArgs{
			Architecture: source.Architecture(),
			Config:       config,
			Description:  source.Description(),
			Devices:      source.LocalDevices(),
			Ephemeral:    source.IsEphemeral(),
			Profiles:     source.Profiles(),
			Project:      source.Project().Name,
			Type:         source.Type(),
			Snapshot:     source.IsSnapshot(),
		}, false)
		if err != nil {
			op.Done(err)
			return err
		}
	}

	if wasRunning {
		err := d.Start(false)
		if err != nil {
			op.Done(err)
			return err
		}
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceRestored.Event(d, map[string]any{"snapshot": source.Name()}))
	d.logger.Info("Restored instance", ctxMap)

	return nil
}

// updateArgs returns the instance's current arguments for an Update call.
func (d *k7d) updateArgs() db.InstanceArgs {
	return db.InstanceArgs{
		Architecture: d.Architecture(),
		Config:       d.LocalConfig(),
		Description:  d.Description(),
		Devices:      d.LocalDevices(),
		Ephemeral:    d.IsEphemeral(),
		Profiles:     d.Profiles(),
		Project:      d.Project().Name,
		Type:         d.Type(),
		Snapshot:     d.IsSnapshot(),
		ExpiryDate:   d.ExpiryDate(),
	}
}

// Rebuild replaces the instance's root disk and boot files with those of a k7d image. The
// instance keeps its name, UUID, k7d identity and vm.driver.
func (d *k7d) Rebuild(img *api.Image, op *operations.Operation) error {
	if img == nil {
		return errK7dUnsupported("Rebuilding as an empty instance (k7d boots from an image's kernel)")
	}

	if img.Properties["requirements.vm_driver"] != k7dImageDriver {
		return api.StatusErrorf(http.StatusBadRequest, "Image %q isn't built for the k7d VM driver (requirements.vm_driver=%q)", img.Fingerprint, img.Properties["requirements.vm_driver"])
	}

	clearBootKeys(d.localConfig)

	return d.rebuildCommon(d, img, op)
}

// Export writes the instance as a k7d image: metadata.yaml with requirements.vm_driver=k7d, the
// boot files and templates in the metadata tarball, and the root disk as qcow2.
func (d *k7d) Export(metaWriter io.Writer, rootfsWriter io.Writer, properties map[string]string, expiration time.Time, tracker *ioprogress.ProgressTracker) (*api.ImageMetadata, error) {
	if d.IsRunning() {
		return nil, errors.New("Cannot export a running instance as an image")
	}

	d.logger.Info("Exporting instance")

	mountInfo, err := d.mount()
	if err != nil {
		return nil, err
	}

	defer func() { _ = d.unmount() }()

	if mountInfo.DiskPath == "" {
		return nil, errors.New("No disk path available from mount")
	}

	volPath, err := d.volumePath()
	if err != nil {
		return nil, err
	}

	_, _, err = d.bootFiles(volPath)
	if err != nil {
		return nil, err
	}

	meta, err := d.exportMetadata(volPath, properties, expiration)
	if err != nil {
		return nil, err
	}

	tmpDir, err := os.MkdirTemp(internalUtil.VarPath("images"), "incus_export_")
	if err != nil {
		return nil, err
	}

	defer func() { _ = os.RemoveAll(tmpDir) }()

	metaData, err := yaml.Marshal(meta)
	if err != nil {
		return nil, err
	}

	metaFile := filepath.Join(tmpDir, "metadata.yaml")
	err = os.WriteFile(metaFile, metaData, 0o644)
	if err != nil {
		return nil, err
	}

	// Convert the raw root disk to qcow2, compressed for a split image.
	rootfsFile := filepath.Join(tmpDir, "rootfs.img")
	cmd := []string{"nice", "-n19", "qemu-img", "convert", "-p", "-f", "raw", "-O", "qcow2"}
	if rootfsWriter != nil {
		cmd = append(cmd, "-c")
	}

	cmd = append(cmd, mountInfo.DiskPath, rootfsFile)

	_, err = apparmor.QemuImg(d.state.OS, cmd, mountInfo.DiskPath, rootfsFile, tracker)
	if err != nil {
		return nil, fmt.Errorf("Failed converting instance to qcow2: %w", err)
	}

	tw := instancewriter.NewInstanceTarWriter(metaWriter, nil)

	addFile := func(name string, path string) error {
		fi, err := os.Lstat(path)
		if err != nil {
			return err
		}

		return tw.WriteFile(name, path, fi, false)
	}

	addTree := func(name string) error {
		root := filepath.Join(volPath, name)
		if !util.PathExists(root) {
			return nil
		}

		return filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
			if err != nil {
				return err
			}

			return tw.WriteFile(path[len(volPath)+1:], path, fi, false)
		})
	}

	err = addFile("metadata.yaml", metaFile)
	if err == nil {
		err = addTree("boot")
	}

	if err == nil {
		err = addTree("templates")
	}

	if err == nil {
		if rootfsWriter == nil {
			err = addFile("rootfs.img", rootfsFile)
		} else {
			err = copyFileTo(rootfsWriter, rootfsFile)
		}
	}

	if err != nil {
		_ = tw.Close()
		return nil, fmt.Errorf("Failed writing the image: %w", err)
	}

	err = tw.Close()
	if err != nil {
		return nil, err
	}

	d.logger.Info("Exported instance")

	return meta, nil
}

// exportMetadata returns the image metadata of an export: the metadata.yaml the instance's image
// left in its volume, updated with the architecture, creation date, expiry and properties, and
// requirements.vm_driver=k7d.
func (d *k7d) exportMetadata(volPath string, properties map[string]string, expiration time.Time) (*api.ImageMetadata, error) {
	meta := &api.ImageMetadata{}

	content, err := os.ReadFile(filepath.Join(volPath, "metadata.yaml"))
	if err == nil {
		err = yaml.Unmarshal(content, meta)
		if err != nil {
			return nil, fmt.Errorf("Failed parsing the instance's metadata.yaml: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	arch := d.architectureName
	if arch == "" {
		arch, err = osarch.ArchitectureName(d.state.OS.Architectures[0])
		if err != nil {
			return nil, err
		}
	}

	meta.Architecture = arch
	meta.CreationDate = time.Now().UTC().Unix()

	if meta.Properties == nil {
		meta.Properties = map[string]string{}
	}

	maps.Copy(meta.Properties, properties)
	meta.Properties["requirements.vm_driver"] = k7dImageDriver

	if !expiration.IsZero() {
		meta.ExpiryDate = expiration.UTC().Unix()
	}

	return meta, nil
}

// copyFileTo copies a file's content to a writer.
func copyFileTo(w io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}

	defer func() { _ = f.Close() }()

	_, err = io.Copy(w, f)

	return err
}

// MigrateSend sends the stopped instance's volume, boot files and snapshots to another server or
// cluster member. k7d has no live migration, so a running instance must be stopped first.
func (d *k7d) MigrateSend(args instance.MigrateSendArgs) error {
	if args.Live {
		return errK7dStateful("Migration")
	}

	if d.IsRunning() {
		return errK7dUnsupported("Migrating a running instance (stop it first)")
	}

	// The transfer itself only uses storage helpers that don't involve QEMU.
	err := d.qemuView().MigrateSend(args)
	if err != nil {
		return err
	}

	return nil
}

// MigrateReceive receives the instance's volume, boot files and snapshots. The instance arrives
// stopped and boots through k7d at its next start.
func (d *k7d) MigrateReceive(args instance.MigrateReceiveArgs) error {
	if args.Live {
		return errK7dStateful("Migration")
	}

	q := d.qemuView()

	err := q.MigrateReceive(args)
	if err != nil {
		return err
	}

	// The receive may have loaded the storage pool for a same-name cluster move.
	d.storagePool = q.storagePool

	return nil
}

// renameSnapshot renames one of the instance's snapshots.
func (d *k7d) renameSnapshot(pool storagePools.Pool, newName string) error {
	oldName := d.Name()
	oldParent, oldSnap, _ := api.GetParentAndSnapshotName(oldName)
	_, newSnap, _ := api.GetParentAndSnapshotName(newName)

	err := pool.RenameInstanceSnapshot(d, newSnap, nil)
	if err != nil {
		return fmt.Errorf("Rename instance snapshot: %w", err)
	}

	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return dbCluster.RenameInstanceSnapshot(ctx, tx.Tx(), d.project.Name, oldParent, oldSnap, newSnap)
	})
	if err != nil {
		return err
	}

	d.name = newName
	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceSnapshotRenamed.Event(d, map[string]any{"old_name": oldName}))

	return nil
}

// k7dSandboxInUse returns whether another instance records the k7d sandbox identity.
func k7dSandboxInUse(s *state.State, sandboxID string, instanceID int) (bool, error) {
	inUse := false

	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		rows, err := tx.Tx().QueryContext(ctx, "SELECT instance_id FROM instances_config WHERE key=? AND value=? AND instance_id<>?", k7dKeySandboxID, sandboxID, instanceID)
		if err != nil {
			return err
		}

		defer func() { _ = rows.Close() }()

		inUse = rows.Next()

		return rows.Err()
	})

	return inUse, err
}
