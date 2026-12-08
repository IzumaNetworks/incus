package drivers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	internalInstance "github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/instance"
	k7dctl "github.com/lxc/incus/v7/internal/server/instance/drivers/k7d"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/state"
	storagePools "github.com/lxc/incus/v7/internal/server/storage"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/util"
)

// Fork stages recorded in a pending fork record.
const (
	k7dForkStageForking    = "forking"
	k7dForkStageForked     = "forked"
	k7dForkStageRegistered = "registered"
)

// k7dForkFaultAfterDaemon names the test hook that ends incusd after k7d forked the VM and before
// Incus registers the child. The hook is armed while the file exists under VarPath("k7d", "fault").
const k7dForkFaultAfterDaemon = "fork-after-daemon"

// k7dForkFaultHold names the test hook that holds a fork after k7d forked the VM until the
// operation is cancelled or the number of seconds in the file elapses.
const k7dForkFaultHold = "fork-hold-after-daemon"

// k7dForkLock serializes forks on this member, so a pending record found while holding it
// belongs to an interrupted fork.
var k7dForkLock sync.Mutex

// k7dForkRecord tracks a fork between the k7d call and the child's registration in Incus.
// A record left behind by an interrupted fork lets the next fork, or the next daemon start,
// stop the orphaned child VM and remove a partly registered child.
type k7dForkRecord struct {
	Project   string    `json:"project"`
	Source    string    `json:"source"`
	Child     string    `json:"child"`
	ChildUUID string    `json:"child_uuid"`
	SandboxID string    `json:"sandbox_id"`
	VMID      string    `json:"vm_id,omitempty"`
	Stage     string    `json:"stage"`
	Started   time.Time `json:"started"`
}

func k7dForkRecordDir() string {
	return internalUtil.VarPath("k7d", "forks")
}

func k7dForkFaultPath(name string) string {
	return internalUtil.VarPath("k7d", "fault", name)
}

func (r *k7dForkRecord) path() string {
	return filepath.Join(k7dForkRecordDir(), r.ChildUUID+".json")
}

func (r *k7dForkRecord) save() error {
	err := os.MkdirAll(k7dForkRecordDir(), 0o700)
	if err != nil {
		return err
	}

	data, err := json.Marshal(r)
	if err != nil {
		return err
	}

	tmp := r.path() + ".tmp"
	err = os.WriteFile(tmp, data, 0o600)
	if err != nil {
		return err
	}

	return os.Rename(tmp, r.path())
}

func (r *k7dForkRecord) remove() {
	_ = os.Remove(r.path())
}

// K7dReconcileForks cleans up after forks that an incusd restart interrupted: it stops each
// orphaned child VM in k7d and deletes each partly registered child instance.
func K7dReconcileForks(s *state.State) {
	k7dForkLock.Lock()
	defer k7dForkLock.Unlock()

	k7dReconcileForksLocked(s)
}

func k7dReconcileForksLocked(s *state.State) {
	entries, err := os.ReadDir(k7dForkRecordDir())
	if err != nil {
		return
	}

	client := k7dctl.NewClient(k7dSocketPath)

	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}

		data, err := os.ReadFile(filepath.Join(k7dForkRecordDir(), entry.Name()))
		if err != nil {
			continue
		}

		rec := k7dForkRecord{}
		err = json.Unmarshal(data, &rec)
		if err != nil || rec.ChildUUID == "" {
			_ = os.Remove(filepath.Join(k7dForkRecordDir(), entry.Name()))
			continue
		}

		l := logger.AddContext(logger.Ctx{"project": rec.Project, "source": rec.Source, "child": rec.Child, "stage": rec.Stage})

		err = k7dReconcileFork(s, client, &rec)
		if err != nil {
			l.Warn("Failed cleaning up interrupted k7d fork", logger.Ctx{"err": err})
			continue
		}

		l.Info("Cleaned up interrupted k7d fork")
		rec.remove()
	}
}

func k7dReconcileFork(s *state.State, client *k7dctl.Client, rec *k7dForkRecord) error {
	// Find the child VM by its sandbox identity: the record may predate k7d's reply.
	vmIDs := []string{}
	if rec.VMID != "" {
		vmIDs = append(vmIDs, rec.VMID)
	}

	vms, err := client.ListVMs()
	if err != nil {
		return err
	}

	for _, vm := range vms {
		if vm.SandboxID == rec.SandboxID && vm.VMID != rec.VMID {
			vmIDs = append(vmIDs, vm.VMID)
		}
	}

	for _, vmID := range vmIDs {
		err := client.StopVM(vmID)
		if err != nil && !errors.Is(err, k7dctl.ErrNoSuchVM) {
			return err
		}
	}

	if rec.Stage != k7dForkStageRegistered {
		return nil
	}

	inst, err := instance.LoadByProjectAndName(s, rec.Project, rec.Child)
	if err != nil {
		if response.IsNotFoundError(err) {
			return nil
		}

		return err
	}

	if inst.LocalConfig()["volatile.uuid"] != rec.ChildUUID {
		return nil
	}

	child, ok := inst.(*k7d)
	if !ok {
		return nil
	}

	err = child.VolatileSet(map[string]string{k7dKeyVMID: ""})
	if err != nil {
		return err
	}

	return child.delete(true, true)
}

// k7dForkDirs returns the names of k7d's per-fork disk directories in a volume.
func k7dForkDirs(volPath string) (map[string]bool, error) {
	entries, err := os.ReadDir(volPath)
	if err != nil {
		return nil, err
	}

	dirs := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), ".k7d-blk-fork-") {
			dirs[entry.Name()] = true
		}
	}

	return dirs, nil
}

// k7dForkHold waits until ctx is cancelled or the hold set by the test hook elapses.
func k7dForkHold(ctx context.Context) error {
	data, err := os.ReadFile(k7dForkFaultPath(k7dForkFaultHold))
	if err != nil {
		return nil
	}

	seconds, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || seconds <= 0 {
		seconds = 30
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(seconds) * time.Second):
		return nil
	}
}

// Fork live-forks the running instance into a new running instance named childName in the same
// project. The child keeps the source's memory, gets its own copy of the root disk and its own
// private network, and owns an Incus volume. Cancelling ctx before the child is registered
// stops the child VM and leaves nothing behind.
func (d *k7d) Fork(ctx context.Context, childName string, op *operations.Operation) (instance.Instance, error) {
	if d.localConfig[k7dGroupTree] != "" {
		return nil, errors.New("Fork a prepared instance with its group")
	}

	k7dForkLock.Lock()
	defer k7dForkLock.Unlock()

	k7dReconcileForksLocked(d.state)

	err := instance.ValidName(childName, false)
	if err != nil {
		return nil, api.StatusErrorf(http.StatusBadRequest, "Invalid child name: %v", err)
	}

	err = d.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		_, err := tx.GetInstanceID(ctx, d.project.Name, childName)
		if err == nil {
			return api.StatusErrorf(http.StatusConflict, "Instance %q already exists", childName)
		}

		if response.IsNotFoundError(err) {
			return nil
		}

		return err
	})
	if err != nil {
		return nil, err
	}

	switch d.statusCode() {
	case api.Running, api.Ready:
	case api.Frozen:
		return nil, api.StatusErrorf(http.StatusBadRequest, "The instance is paused; resume it before forking")
	default:
		return nil, api.StatusErrorf(http.StatusBadRequest, "The instance must be running to be forked")
	}

	vmID := d.localConfig[k7dKeyVMID]

	mountInfo, err := d.mount()
	if err != nil {
		return nil, err
	}

	defer func() { _ = d.unmount() }()

	info, err := os.Stat(mountInfo.DiskPath)
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() {
		return nil, errK7dUnsupported("Forking an instance whose root disk isn't a file")
	}

	volPath, err := d.volumePath()
	if err != nil {
		return nil, err
	}

	err = d.grantDaemonAccess(volPath, mountInfo.DiskPath)
	if err != nil {
		return nil, fmt.Errorf("Failed granting k7d access to the instance volume: %w", err)
	}

	before, err := k7dForkDirs(volPath)
	if err != nil {
		return nil, err
	}

	childUUID := uuid.New().String()
	rec := &k7dForkRecord{
		Project:   d.project.Name,
		Source:    d.name,
		Child:     childName,
		ChildUUID: childUUID,
		SandboxID: fmt.Sprintf("i%s_%s", strings.ReplaceAll(childUUID, "-", ""), d.project.Name),
		Stage:     k7dForkStageForking,
		Started:   time.Now().UTC(),
	}

	err = rec.save()
	if err != nil {
		return nil, fmt.Errorf("Failed recording pending fork: %w", err)
	}

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(rec.remove)

	forked, err := d.client().ForkVM(vmID, rec.SandboxID)
	if err != nil {
		return nil, fmt.Errorf("Failed forking k7d VM %q: %w", vmID, err)
	}

	reverter.Add(func() { _ = d.client().StopVM(forked.VMID) })

	d.logger.Info("Forked k7d VM", logger.Ctx{"vm_id": vmID, "child_vm_id": forked.VMID, "child": childName, "guest_cid": forked.GuestCID})

	rec.VMID = forked.VMID
	rec.Stage = k7dForkStageForked
	err = rec.save()
	if err != nil {
		return nil, fmt.Errorf("Failed recording pending fork: %w", err)
	}

	if util.PathExists(k7dForkFaultPath(k7dForkFaultAfterDaemon)) {
		d.logger.Warn("Fork fault hook armed: exiting after the k7d fork", logger.Ctx{"child": childName})
		os.Exit(1)
	}

	err = k7dForkHold(ctx)
	if err != nil {
		return nil, err
	}

	// Find the disk k7d cloned for the child next to the source's root disk.
	after, err := k7dForkDirs(volPath)
	if err != nil {
		return nil, err
	}

	forkDisk := ""
	for name := range after {
		if before[name] {
			continue
		}

		candidate := filepath.Join(volPath, name, "blk0-"+filepath.Base(mountInfo.DiskPath))
		if util.PathExists(candidate) {
			forkDisk = candidate
			break
		}
	}

	if forkDisk == "" {
		return nil, errors.New("Failed finding the root disk k7d cloned for the child")
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Register the child with the source's configuration and devices.
	config := map[string]string{}
	for k, v := range d.localConfig {
		if strings.HasPrefix(k, internalInstance.ConfigVolatilePrefix) {
			continue
		}

		config[k] = v
	}

	config["volatile.uuid"] = childUUID
	config[k7dKeySandboxID] = rec.SandboxID

	args := db.InstanceArgs{
		Project:      d.project.Name,
		Name:         childName,
		Type:         instancetype.VM,
		BaseImage:    d.localConfig["volatile.base_image"],
		Architecture: d.architecture,
		Config:       config,
		Description:  d.description,
		Devices:      d.localDevices.Clone(),
		Profiles:     d.profiles,
	}

	childInst, instOp, cleanup, err := instance.CreateInternal(d.state, args, op, true, true, false)
	if err != nil {
		return nil, fmt.Errorf("Failed creating child instance record: %w", err)
	}

	reverter.Add(cleanup)
	defer instOp.Done(nil)

	rec.Stage = k7dForkStageRegistered
	err = rec.save()
	if err != nil {
		return nil, fmt.Errorf("Failed recording pending fork: %w", err)
	}

	child, ok := childInst.(*k7d)
	if !ok {
		return nil, errors.New("The child instance doesn't use the k7d VM driver")
	}

	pool, err := storagePools.LoadByInstance(d.state, child)
	if err != nil {
		return nil, fmt.Errorf("Failed loading child storage pool: %w", err)
	}

	err = pool.CreateInstance(child, nil)
	if err != nil {
		return nil, fmt.Errorf("Failed creating child volume: %w", err)
	}

	reverter.Add(func() { _ = child.delete(true, true) })

	childMount, err := child.mount()
	if err != nil {
		return nil, err
	}

	err = child.adoptForkFiles(volPath, forkDisk, childMount.DiskPath)
	if err != nil {
		_ = child.unmount()
		return nil, err
	}

	err = child.claimCID(forked.GuestCID)
	if err != nil {
		_ = child.unmount()
		return nil, err
	}

	err = child.VolatileSet(map[string]string{
		k7dKeyVMID:                  forked.VMID,
		k7dKeyCID:                   strconv.FormatUint(forked.GuestCID, 10),
		k7dKeySandboxID:             rec.SandboxID,
		k7dKeyPaused:                "",
		"volatile.last_state.ready": "false",
	})
	if err != nil {
		_ = child.unmount()
		return nil, err
	}

	err = child.recordLastState()
	if err != nil {
		return nil, err
	}

	err = child.UpdateBackupFile()
	if err != nil {
		return nil, err
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	reverter.Success()
	rec.remove()

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceStarted.Event(child, map[string]any{"forked-from": d.name}))
	child.logger.Info("Started forked k7d VM", logger.Ctx{"source": d.name, "vm_id": forked.VMID, "guest_cid": forked.GuestCID})

	return child, nil
}

// adoptForkFiles gives the child's volume the disk k7d cloned for it and the files the
// running guest depends on: the boot files and the agent certificates it holds in memory.
func (d *k7d) adoptForkFiles(sourceVolPath string, forkDisk string, rootDisk string) error {
	// The hard link keeps the cloned disk when k7d removes its fork directory.
	err := os.Remove(rootDisk)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	err = os.Link(forkDisk, rootDisk)
	if err != nil {
		return fmt.Errorf("Failed linking the child's root disk: %w", err)
	}

	err = os.Chown(rootDisk, 0, 0)
	if err != nil {
		return err
	}

	err = os.Chmod(rootDisk, 0o600)
	if err != nil {
		return err
	}

	childPath := d.Path()

	err = os.MkdirAll(filepath.Join(childPath, "boot"), 0o755)
	if err != nil {
		return err
	}

	for _, name := range []string{k7dKernelFile, k7dCmdlineFile, "metadata.yaml", "agent.crt", "agent.key", "agent-client.crt", "agent-client.key"} {
		src := filepath.Join(sourceVolPath, name)
		info, err := os.Stat(src)
		if err != nil {
			continue
		}

		dst := filepath.Join(childPath, name)
		err = internalUtil.FileCopy(src, dst)
		if err != nil {
			return fmt.Errorf("Failed copying %q to the child: %w", name, err)
		}

		err = os.Chmod(dst, info.Mode().Perm())
		if err != nil {
			return err
		}
	}

	templates := filepath.Join(sourceVolPath, "templates")
	if util.PathExists(templates) {
		err = internalUtil.DirCopy(templates, filepath.Join(childPath, "templates"))
		if err != nil {
			return fmt.Errorf("Failed copying templates to the child: %w", err)
		}
	}

	return nil
}

// Ensure the k7d driver provides live fork.
var _ instance.Forker = (*k7d)(nil)
