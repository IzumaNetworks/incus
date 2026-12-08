package drivers

import (
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/sftp"

	"github.com/lxc/incus/v7/internal/server/cgroup"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/device"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/instance"
	k7dctl "github.com/lxc/incus/v7/internal/server/instance/drivers/k7d"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/instance/operationlock"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	"github.com/lxc/incus/v7/internal/server/metrics"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/state"
	storagePools "github.com/lxc/incus/v7/internal/server/storage"
	storageDrivers "github.com/lxc/incus/v7/internal/server/storage/drivers"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/osarch"
	"github.com/lxc/incus/v7/shared/osinfo"
	"github.com/lxc/incus/v7/shared/revert"
	localtls "github.com/lxc/incus/v7/shared/tls"
	"github.com/lxc/incus/v7/shared/uefi"
	"github.com/lxc/incus/v7/shared/util"
)

// k7d volatile keys. Incus owns the instance; these map it to its k7d identity.
const (
	// k7dKeyVMID records the k7d VM identifier of the current boot.
	k7dKeyVMID = "volatile.k7d.vm_id"

	// k7dKeySandboxID records the project-scoped identity Incus gives k7d for this instance.
	k7dKeySandboxID = "volatile.k7d.sandbox_id"

	// k7dKeyPaused records that the VM's vCPUs are paused (k7d reports paused native VMs as running).
	k7dKeyPaused = "volatile.k7d.paused"

	// k7dKeyCID is the guest vsock context ID; k7d assigns it at each boot.
	k7dKeyCID = "volatile.vsock_id"
)

// k7d boot files carried by the image's metadata tarball and unpacked into the instance's volume.
const (
	k7dKernelFile  = "boot/vmlinuz"
	k7dCmdlineFile = "boot/cmdline"
	k7dConfigDisk  = "k7d-config.img"
)

// k7dSocketPath is the k7d control socket the driver uses.
var k7dSocketPath = k7dctl.DefaultSocketPath

// errK7dUnsupported is returned for operations the k7d driver doesn't provide.
func errK7dUnsupported(what string) error {
	return api.StatusErrorf(http.StatusNotImplemented, "%s isn't supported by the k7d VM driver", what)
}

// k7d is the k7d virtual machine driver. k7d boots each VM from a kernel and raw disks
// held in the instance's Incus volume; Incus owns the stopped state.
type k7d struct {
	common

	architectureName string
}

// k7dInstantiate creates a k7d struct without expanding config.
func k7dInstantiate(s *state.State, args db.InstanceArgs, p api.Project, op *operations.Operation) *k7d {
	d := &k7d{
		common: common{
			state: s,
			op:    op,

			architecture: args.Architecture,
			creationDate: args.CreationDate,
			dbType:       args.Type,
			description:  args.Description,
			ephemeral:    args.Ephemeral,
			expiryDate:   args.ExpiryDate,
			id:           args.ID,
			lastUsedDate: args.LastUsedDate,
			localConfig:  args.Config,
			localDevices: args.Devices,
			logger:       logger.AddContext(logger.Ctx{"instanceType": args.Type, "instance": args.Name, "project": args.Project, "driver": "k7d"}),
			name:         args.Name,
			node:         args.Node,
			profiles:     args.Profiles,
			project:      p,
			isSnapshot:   args.Snapshot,
			stateful:     args.Stateful,
		},
	}

	archName, err := osarch.ArchitectureName(d.architecture)
	if err == nil {
		d.architectureName = archName
	}

	if d.expiryDate.IsZero() {
		d.expiryDate = time.Time{}
	}

	if d.creationDate.IsZero() {
		d.creationDate = time.Time{}
	}

	if d.lastUsedDate.IsZero() {
		d.lastUsedDate = time.Time{}
	}

	return d
}

// k7dLoad creates a k7d instance from the supplied InstanceArgs.
func k7dLoad(s *state.State, args db.InstanceArgs, p api.Project) (instance.Instance, error) {
	d := k7dInstantiate(s, args, p, nil)

	err := d.expandConfig()
	if err != nil {
		return nil, err
	}

	return d, nil
}

// k7dCreate validates a new k7d instance and adds its devices.
// Returns a revert fail function that can be used to undo this function if a subsequent step fails.
func k7dCreate(s *state.State, args db.InstanceArgs, p api.Project, partialDeviceValidation bool, op *operations.Operation) (instance.Instance, revert.Hook, error) {
	reverter := revert.New()
	defer reverter.Fail()

	d := k7dInstantiate(s, args, p, op)

	if args.Snapshot {
		d.logger.Info("Creating instance snapshot", logger.Ctx{"ephemeral": d.ephemeral})
	} else {
		d.logger.Info("Creating instance", logger.Ctx{"ephemeral": d.ephemeral})
	}

	err := d.expandConfig()
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to expand config: %w", err)
	}

	if !args.Snapshot {
		err = instance.ValidConfig(s.OS, d.expandedConfig, true, instancetype.Any)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid config: %w", err)
		}

		err = instance.ValidDevices(s, d.project, d.Type(), d.localDevices, d.expandedDevices)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid devices: %w", err)
		}

		err = d.checkDevices()
		if err != nil {
			return nil, nil, err
		}
	}

	_, rootDiskDevice, err := d.getRootDiskDevice()
	if err != nil {
		return nil, nil, fmt.Errorf("Failed getting root disk: %w", err)
	}

	if rootDiskDevice["pool"] == "" {
		return nil, nil, errors.New("The instance's root device is missing the pool property")
	}

	d.storagePool, err = storagePools.LoadByName(d.state, rootDiskDevice["pool"])
	if err != nil {
		return nil, nil, fmt.Errorf("Failed loading storage pool: %w", err)
	}

	volType, err := storagePools.InstanceTypeToVolumeType(d.Type())
	if err != nil {
		return nil, nil, err
	}

	if !slices.Contains(d.storagePool.Driver().Info().VolumeTypes, volType) {
		return nil, nil, errors.New("Storage pool does not support instance type")
	}

	if !d.IsSnapshot() {
		// A new record has no VM yet, but an imported or received configuration may still
		// name the VM of a boot elsewhere.
		stale := map[string]string{}
		for _, key := range k7dBootKeys {
			if d.localConfig[key] != "" {
				stale[key] = ""
			}
		}

		// An imported instance keeps its k7d identity unless another instance already has it.
		sandboxID := d.localConfig[k7dKeySandboxID]
		if sandboxID != "" {
			inUse, err := k7dSandboxInUse(d.state, sandboxID, d.id)
			if err != nil {
				return nil, nil, err
			}

			if inUse {
				stale[k7dKeySandboxID] = fmt.Sprintf("i%s_%s", strings.ReplaceAll(uuid.New().String(), "-", ""), d.project.Name)
			}
		}

		if len(stale) > 0 {
			err = d.VolatileSet(stale)
			if err != nil {
				return nil, nil, err
			}
		}

		cleanup, err := d.devicesAdd(d, false, partialDeviceValidation)
		if err != nil {
			return nil, nil, err
		}

		reverter.Add(cleanup)
	}

	if d.isSnapshot {
		d.logger.Info("Created instance snapshot", logger.Ctx{"ephemeral": d.ephemeral})
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceSnapshotCreated.Event(d, nil))
	} else {
		d.logger.Info("Created instance", logger.Ctx{"ephemeral": d.ephemeral})

		err = d.state.Authorizer.AddInstance(d.state.ShutdownCtx, d.project.Name, d.Name())
		if err != nil {
			logger.Error("Failed to add instance to authorizer", logger.Ctx{"name": d.Name(), "project": d.project.Name, "error": err})
		}

		reverter.Add(func() { _ = d.state.Authorizer.DeleteInstance(d.state.ShutdownCtx, d.project.Name, d.Name()) })

		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceCreated.Event(d, map[string]any{
			"type":         api.InstanceTypeVM,
			"storage-pool": d.storagePool.Name(),
			"location":     d.Location(),
		}))
	}

	cleanup := reverter.Clone().Fail
	reverter.Success()

	return d, cleanup, nil
}

// client returns a k7d control socket client.
func (d *k7d) client() *k7dctl.Client {
	return k7dctl.NewClient(k7dSocketPath)
}

// Info returns the k7d driver's status: operational when the k7d control socket answers.
func (d *k7d) Info() instance.Info {
	data := instance.Info{
		Name:     "k7d",
		Features: map[string]any{"fork": true},
		Type:     instancetype.VM,
	}

	if !util.PathExists("/dev/kvm") {
		data.Error = errors.New("KVM support is missing (no /dev/kvm)")
		return data
	}

	version, err := d.client().Ping()
	if err != nil {
		data.Error = err
		return data
	}

	data.Version = version
	data.Features["socket"] = k7dSocketPath

	return data
}

// sandboxID returns the identity Incus gives k7d for this instance. It is scoped to the
// project and stays stable across renames.
func (d *k7d) sandboxID() (string, error) {
	id := d.localConfig[k7dKeySandboxID]
	if id != "" {
		return id, nil
	}

	instUUID := d.localConfig["volatile.uuid"]
	if instUUID == "" {
		instUUID = uuid.New().String()
	}

	// k7d names a forked child's bridge after the first 10 characters of its sandbox identity,
	// so the identity starts with the instance UUID.
	id = fmt.Sprintf("i%s_%s", strings.ReplaceAll(instUUID, "-", ""), d.project.Name)

	err := d.VolatileSet(map[string]string{"volatile.uuid": instUUID, k7dKeySandboxID: id})
	if err != nil {
		return "", err
	}

	return id, nil
}

// clusterID names the instance's private k7d bridge (k7d uses the first 10 characters), taken from
// the start of its sandbox identity.
func (d *k7d) clusterID(sandboxID string) string {
	if len(sandboxID) >= 10 {
		return sandboxID[:10]
	}

	return "i" + strings.ReplaceAll(uuid.New().String(), "-", "")[:9]
}

// vmID returns the k7d VM identifier of the current boot, reconciling it with k7d.
// It returns an empty string when k7d runs no VM for this instance.
func (d *k7d) vmID() (string, error) {
	vmID := d.localConfig[k7dKeyVMID]
	if vmID == "" {
		return "", nil
	}

	vm, err := d.client().VMStatus(vmID)
	if err != nil {
		if errors.Is(err, k7dctl.ErrNoSuchVM) {
			return "", nil
		}

		return "", err
	}

	// A VM identifier recorded elsewhere (a snapshot, a backup, another member) can name a
	// different instance's VM on this k7d; k7d reuses identifiers across restarts.
	if vm.SandboxID != "" && vm.SandboxID != d.localConfig[k7dKeySandboxID] {
		return "", nil
	}

	return vmID, nil
}

// statusCode returns the instance's status from k7d.
func (d *k7d) statusCode() api.StatusCode {
	op := operationlock.Get(d.Project().Name, d.Name())
	if op != nil {
		if op.Action() == operationlock.ActionStart {
			return api.Stopped
		}

		if op.Action() == operationlock.ActionStop {
			return api.Running
		}
	}

	if d.IsSnapshot() {
		return api.Stopped
	}

	if d.localConfig[k7dGroupTree] != "" && d.localConfig[k7dGroupNode] != "" {
		return d.groupStatus()
	}

	vmID, err := d.vmID()
	if err != nil {
		d.logger.Warn("Failed getting k7d VM status", logger.Ctx{"err": err})
		return api.Error
	}

	if vmID == "" {
		return api.Stopped
	}

	if util.IsTrue(d.localConfig[k7dKeyPaused]) {
		return api.Frozen
	}

	if util.IsTrue(d.localConfig["volatile.last_state.ready"]) {
		return api.Ready
	}

	return api.Running
}

// State returns the instance's state code.
func (d *k7d) State() string {
	return strings.ToUpper(d.statusCode().String())
}

// IsRunning returns whether or not the instance is running.
func (d *k7d) IsRunning() bool {
	return d.isRunningStatusCode(d.statusCode())
}

// IsFrozen returns whether the instance is frozen.
func (d *k7d) IsFrozen() bool {
	return d.statusCode() == api.Frozen
}

// IsPrivileged does not apply to virtual machines.
func (d *k7d) IsPrivileged() bool {
	return false
}

// InitPID returns 0: the guest runs inside the k7d daemon.
func (d *k7d) InitPID() int {
	return 0
}

// LogFilePath returns the instance's log path.
func (d *k7d) LogFilePath() string {
	return filepath.Join(d.LogPath(), "k7d.log")
}

// volumePath returns the real path of the instance's volume, as k7d requires symlink-free paths.
func (d *k7d) volumePath() (string, error) {
	return filepath.EvalSymlinks(d.Path())
}

// mount mounts the instance's volume and returns the root disk path.
func (d *k7d) mount() (*storagePools.MountInfo, error) {
	pool, err := d.getStoragePool()
	if err != nil {
		return nil, err
	}

	return pool.MountInstance(d, nil)
}

// unmount unmounts the instance's volume.
func (d *k7d) unmount() error {
	pool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	return pool.UnmountInstance(d, nil)
}

// k7dDaemonUID returns the uid k7d's VM broker runs as: the owner of the control socket.
func k7dDaemonUID() (int, error) {
	var st fs.FileInfo
	st, err := os.Stat(k7dSocketPath)
	if err != nil {
		return -1, err
	}

	uid, ok := fileOwnerUID(st)
	if !ok {
		return -1, fmt.Errorf("Failed reading owner of %q", k7dSocketPath)
	}

	return uid, nil
}

// grantDaemonAccess gives the k7d daemon's uid the access to the instance volume it needs to
// read the kernel and to reflink the root disk next to itself when forking.
func (d *k7d) grantDaemonAccess(volPath string, rootDisk string) error {
	uid, err := k7dDaemonUID()
	if err != nil {
		return err
	}

	if uid == 0 {
		return nil
	}

	// The pool keeps its VM directory private. The broker needs search access to
	// reach its own volumes without listing the other instances.
	_, err = runSetfacl("-m", fmt.Sprintf("u:%d:--x", uid), filepath.Dir(volPath))
	if err != nil {
		return err
	}

	_, err = runSetfacl("-m", fmt.Sprintf("u:%d:rwx", uid), volPath)
	if err != nil {
		return err
	}

	paths := []string{filepath.Join(volPath, "boot"), filepath.Join(volPath, k7dKernelFile)}
	if rootDisk != "" {
		info, err := os.Stat(rootDisk)
		if err == nil && info.Mode().IsRegular() {
			paths = append(paths, rootDisk)
		}
	}

	for _, p := range paths {
		perm := "r"
		info, err := os.Stat(p)
		if err != nil {
			return err
		}

		if info.IsDir() {
			perm = "rx"
		}

		_, err = runSetfacl("-m", fmt.Sprintf("u:%d:%s", uid, perm), p)
		if err != nil {
			return err
		}
	}

	return nil
}

// bootFiles returns the kernel path and kernel command line carried by the instance's image.
func (d *k7d) bootFiles(volPath string) (string, string, error) {
	kernel := filepath.Join(volPath, k7dKernelFile)
	if !util.PathExists(kernel) {
		return "", "", fmt.Errorf("The instance's volume holds no k7d kernel (%s); create the instance from an image built for k7d", k7dKernelFile)
	}

	cmdline, err := os.ReadFile(filepath.Join(volPath, k7dCmdlineFile))
	if err != nil {
		return "", "", fmt.Errorf("The instance's volume holds no k7d kernel command line (%s): %w", k7dCmdlineFile, err)
	}

	return kernel, strings.TrimSpace(string(cmdline)), nil
}

// hasNIC returns true when the instance has a NIC device; it gets a private k7d bridge.
func (d *k7d) hasNIC() bool {
	for _, dev := range d.expandedDevices {
		if dev["type"] == "nic" {
			return true
		}
	}

	return false
}

// Start starts the instance.
func (d *k7d) Start(stateful bool) error {
	if d.localConfig[k7dGroupTree] != "" {
		return errors.New("Manage this prepared VM through its instance group")
	}

	if stateful {
		return errK7dUnsupported("Stateful start")
	}

	err := d.validateStartup(stateful, d.statusCode())
	if err != nil {
		return err
	}

	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionStart, []operationlock.Action{operationlock.ActionRestart, operationlock.ActionRestore}, false, false)
	if err != nil {
		if errors.Is(err, operationlock.ErrNonReusuableSucceeded) {
			return nil
		}

		return fmt.Errorf("Failed to create instance start operation: %w", err)
	}

	err = d.start(op, nil)
	op.Done(err)

	return err
}

func (d *k7d) start(op *operationlock.InstanceOperation, groupNetwork *k7dctl.NetConfig) error {
	reverter := revert.New()
	defer reverter.Fail()

	err := d.checkDevices()
	if err != nil {
		return err
	}

	err = os.MkdirAll(d.LogPath(), 0o700)
	if err != nil {
		return err
	}

	mountInfo, err := d.mount()
	if err != nil {
		return err
	}

	reverter.Add(func() { _ = d.unmount() })

	volPath, err := d.volumePath()
	if err != nil {
		return err
	}

	kernel, cmdline, err := d.bootFiles(volPath)
	if err != nil {
		return err
	}

	// Build the agent configuration and its read-only disk.
	q := d.qemuView()
	// The k7d config disk carries the agent binary because the guest has no 9p agent share.
	embeddedAgent := ""
	if dir := os.Getenv("INCUS_AGENT_PATH"); dir != "" {
		embeddedAgent = filepath.Join(dir, "incus-agent.linux."+d.architectureName)
	}

	err = q.generateConfigShare(embeddedAgent)
	if err != nil {
		return fmt.Errorf("Failed generating agent configuration: %w", err)
	}

	configDisk := filepath.Join(volPath, k7dConfigDisk)
	err = buildAgentConfigDisk(filepath.Join(d.Path(), "config"), configDisk)
	if err != nil {
		return err
	}

	err = d.grantDaemonAccess(volPath, mountInfo.DiskPath)
	if err != nil {
		return fmt.Errorf("Failed granting k7d access to the instance volume: %w", err)
	}

	res, err := k7dParseResources(d.expandedConfig)
	if err != nil {
		return err
	}

	sandboxID, err := d.sandboxID()
	if err != nil {
		return err
	}

	config := k7dctl.VMConfig{
		Kernel:   kernel,
		Cmdline:  cmdline,
		MemoryMB: res.MemoryMB,
		VCPUs:    res.VCPUs,
		Vsock:    true,
		BlockDevices: []k7dctl.BlockDeviceConfig{
			{HostPath: mountInfo.DiskPath},
			{HostPath: configDisk, ReadOnly: true},
		},
		SandboxID: sandboxID,
	}

	if res.CPUQuota > 0 {
		config.CPUQuota = &res.CPUQuota
		config.CPUPeriod = &res.CPUPeriod
	}

	if d.hasNIC() {
		index := uint32(0)
		config.Network = &k7dctl.NetConfig{ClusterID: d.clusterID(sandboxID), VMIndex: &index}
		if groupNetwork != nil {
			config.Network = groupNetwork
			index = *groupNetwork.VMIndex
		}

		config.Cmdline += fmt.Sprintf(" k7d.ip=10.200.0.%d/24,10.200.0.1,%s", index+2, k7dGuestNIC)
	}

	vm, err := d.client().CreateVM(config)
	if err != nil {
		return fmt.Errorf("Failed creating k7d VM: %w", err)
	}

	reverter.Add(func() { _ = d.client().StopVM(vm.VMID) })

	if vm.Pooled {
		return errors.New("k7d served the VM from its warm pool instead of the instance's disk")
	}

	err = d.claimCID(vm.GuestCID)
	if err != nil {
		return err
	}

	err = d.VolatileSet(map[string]string{
		k7dKeyVMID:                  vm.VMID,
		k7dKeyCID:                   strconv.FormatUint(vm.GuestCID, 10),
		k7dKeyPaused:                "",
		"volatile.last_state.ready": "false",
	})
	if err != nil {
		return err
	}

	err = d.recordLastState()
	if err != nil {
		return err
	}

	reverter.Success()

	if op.Action() == operationlock.ActionStart {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceStarted.Event(d, nil))
	}

	d.logger.Info("Started k7d VM", logger.Ctx{"vm_id": vm.VMID, "guest_cid": vm.GuestCID})

	return nil
}

// claimCID fails when another instance on this member records the guest context ID k7d assigned.
func (d *k7d) claimCID(cid uint64) error {
	if cid > uint64(^uint32(0)) {
		return fmt.Errorf("k7d assigned guest CID %d outside the 32-bit vsock range", cid)
	}

	return d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		other, err := tx.GetLocalInstanceWithVsockID(ctx, int(cid))
		if err != nil {
			if response.IsNotFoundError(err) {
				return nil
			}

			return err
		}

		if other.Project != d.project.Name || other.Name != d.name {
			return fmt.Errorf("k7d assigned guest CID %d, which instance %q in project %q already records", cid, other.Name, other.Project)
		}

		return nil
	})
}

// saveConsoleLog stores the guest's serial output so it stays readable after a stop.
func (d *k7d) saveConsoleLog(vmID string) {
	console, err := d.client().DumpSerial(vmID)
	if err != nil {
		return
	}

	_ = os.WriteFile(d.ConsoleBufferLogPath(), []byte(console), 0o600)
}

// Stop stops the instance: k7d shuts the VM down and forgets it.
func (d *k7d) Stop(stateful bool) error {
	if d.localConfig[k7dGroupTree] != "" {
		return errors.New("Manage this prepared VM through its instance group")
	}

	if stateful {
		return errK7dUnsupported("Stateful stop")
	}

	statusCode := d.statusCode()
	if !d.isRunningStatusCode(statusCode) && statusCode != api.Error && statusCode != api.Frozen {
		return ErrInstanceIsStopped
	}

	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionStop, []operationlock.Action{operationlock.ActionRestart, operationlock.ActionRestore, operationlock.ActionMigrate}, false, true)
	if err != nil {
		if errors.Is(err, operationlock.ErrNonReusuableSucceeded) {
			return nil
		}

		return err
	}

	err = d.stop(op)
	op.Done(err)

	return err
}

func (d *k7d) stop(op *operationlock.InstanceOperation) error {
	vmID := d.localConfig[k7dKeyVMID]
	if vmID != "" {
		d.saveConsoleLog(vmID)

		err := d.client().StopVM(vmID)
		if err != nil && !errors.Is(err, k7dctl.ErrNoSuchVM) {
			return fmt.Errorf("Failed stopping k7d VM %q: %w", vmID, err)
		}
	}

	volatile := map[string]string{k7dKeyVMID: "", k7dKeyPaused: "", "volatile.last_state.ready": "false"}
	if d.state.HostShutdownCtx.Err() == nil {
		volatile["volatile.last_state.power"] = instance.PowerStateStopped
	}

	err := d.VolatileSet(volatile)
	if err != nil {
		d.logger.Error("Failed recording last power state", logger.Ctx{"err": err})
	}

	err = d.unmount()
	if err != nil && !errors.Is(err, storageDrivers.ErrInUse) {
		return fmt.Errorf("Failed unmounting instance: %w", err)
	}

	if op.Action() == operationlock.ActionStop {
		if op.GetInstanceInitiated() {
			d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceShutdown.Event(d, nil))
		} else {
			d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceStopped.Event(d, nil))
		}
	}

	if d.ephemeral && op.Action() == operationlock.ActionStop {
		return d.delete(true, true)
	}

	return nil
}

// Shutdown flushes the guest's file systems through the agent, then stops the VM.
// k7d has no guest power-off signal.
func (d *k7d) Shutdown(timeout time.Duration) error {
	if d.localConfig[k7dGroupTree] != "" {
		return errors.New("Manage this prepared VM through its instance group")
	}

	statusCode := d.statusCode()
	if !d.isRunningStatusCode(statusCode) {
		return ErrInstanceIsStopped
	}

	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionStop, []operationlock.Action{operationlock.ActionRestart}, true, false)
	if err != nil {
		if errors.Is(err, operationlock.ErrNonReusuableSucceeded) {
			return nil
		}

		return err
	}

	err = d.agentSync(timeout)
	if err != nil {
		d.logger.Warn("Failed flushing guest file systems before stop", logger.Ctx{"err": err})
	}

	err = d.stop(op)
	op.Done(err)

	return err
}

// Restart restarts the instance.
func (d *k7d) Restart(timeout time.Duration) error {
	return d.restartCommon(d, timeout)
}

// Freeze pauses the VM's vCPUs.
func (d *k7d) Freeze() error {
	if d.localConfig[k7dGroupTree] != "" {
		return errors.New("Manage this prepared VM through its instance group")
	}

	if !d.IsRunning() {
		return errors.New("The instance isn't running")
	}

	err := d.client().PauseVM(d.localConfig[k7dKeyVMID])
	if err != nil {
		return err
	}

	err = d.VolatileSet(map[string]string{k7dKeyPaused: "true"})
	if err != nil {
		return err
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstancePaused.Event(d, nil))

	return nil
}

// Unfreeze resumes the VM's vCPUs.
func (d *k7d) Unfreeze() error {
	if d.localConfig[k7dGroupTree] != "" {
		return errors.New("Manage this prepared VM through its instance group")
	}

	if !d.IsFrozen() {
		return errors.New("The instance isn't paused")
	}

	err := d.client().ResumeVM(d.localConfig[k7dKeyVMID])
	if err != nil {
		return err
	}

	err = d.VolatileSet(map[string]string{k7dKeyPaused: ""})
	if err != nil {
		return err
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceResumed.Event(d, nil))

	return nil
}

// ReloadDevice isn't provided by the k7d driver.
func (d *k7d) ReloadDevice(devName string) error {
	return errK7dUnsupported("Device reload")
}

// RegisterDevices calls the Register() function on all of the instance's devices.
func (d *k7d) RegisterDevices() {
	d.devicesRegister(d)
}

// UpdateBackupFile writes the instance's backup.yaml into its volume.
func (d *k7d) UpdateBackupFile() error {
	unlock, err := d.updateBackupFileLock(context.Background())
	if err != nil {
		return err
	}

	defer unlock()

	pool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	return pool.UpdateInstanceBackupFile(d, true, nil)
}

// CanLiveMigrate returns false: k7d VMs don't move between members.
func (d *k7d) CanLiveMigrate() bool {
	return false
}

// CanMigrate returns whether the instance can be migrated.
func (d *k7d) CanMigrate() string {
	return "stop"
}

// CGroup isn't provided for VMs.
func (d *k7d) CGroup() (*cgroup.CGroup, error) {
	return nil, instance.ErrNotImplemented
}

// CheckCapability reports what k7d lacks: a VGA console, guest memory dumps and saved runtime state.
func (d *k7d) CheckCapability(name string) error {
	switch name {
	case instance.CapabilityManagedBridgeDHCP:
		return errK7dUnsupported("A DHCP reservation on an Incus-managed bridge")
	case instance.CapabilityConsoleVGA:
		return errK7dUnsupported("A VGA console")
	case instance.CapabilityMemoryDump:
		return errK7dUnsupported("Guest memory dumps")
	case instance.CapabilityStatefulState:
		return errK7dUnsupported("Saved runtime state (stateful snapshots, stops and starts, and live migration)")
	}

	return nil
}

// ConsoleLog returns the guest's serial output.
func (d *k7d) ConsoleLog() (string, error) {
	vmID, err := d.vmID()
	if err != nil {
		return "", err
	}

	if vmID == "" {
		content, err := os.ReadFile(d.ConsoleBufferLogPath())
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", nil
			}

			return "", err
		}

		return string(content), nil
	}

	return d.client().DumpSerial(vmID)
}

// ConsoleScreenshot isn't provided by the k7d driver.
func (d *k7d) ConsoleScreenshot(screenshotFile *os.File) error {
	return errK7dUnsupported("A VGA console")
}

// DumpGuestMemory isn't provided by the k7d driver.
func (d *k7d) DumpGuestMemory(w *os.File, format string) error {
	return d.CheckCapability(instance.CapabilityMemoryDump)
}

// DeviceEventHandler isn't used by the k7d driver.
func (d *k7d) DeviceEventHandler(runConf *deviceConfig.RunConfig) error {
	return nil
}

// OnHook isn't used by the k7d driver.
func (d *k7d) OnHook(hookName string, args map[string]string) error {
	return nil
}

// FillNetworkDevice fills in the MAC address k7d gives the guest NIC, so device code that keys on
// the MAC (such as lease cleanup on removal) sees the guest's real address.
func (d *k7d) FillNetworkDevice(name string, m deviceConfig.Device) (deviceConfig.Device, error) {
	newDevice := m.Clone()
	if newDevice["type"] == "nic" && newDevice["hwaddr"] == "" {
		newDevice["hwaddr"] = k7dGuestMAC
		if index := d.localConfig[k7dGroupIndex]; index != "" {
			i, err := strconv.ParseUint(index, 10, 8)
			if err != nil || i > 252 {
				return nil, errors.New("Invalid k7d group network index")
			}
			newDevice["hwaddr"] = fmt.Sprintf("aa:bb:00:00:00:%02x", i+2)
		}
	}

	return newDevice, nil
}

// LockExclusive attempts to get exclusive access to the instance's root volume.
func (d *k7d) LockExclusive() (*operationlock.InstanceOperation, error) {
	if d.IsRunning() {
		return nil, errors.New("Instance is running")
	}

	return operationlock.Create(d.Project().Name, d.Name(), d.op, operationlock.ActionCreate, false, false)
}

// Metrics returns the guest agent's metrics.
func (d *k7d) Metrics() (*metrics.MetricSet, error) {
	if !d.IsRunning() {
		return nil, ErrInstanceIsStopped
	}

	return d.getAgentMetrics()
}

// AgentCertificate returns the server certificate of the guest agent.
func (d *k7d) AgentCertificate() *x509.Certificate {
	agentCert := filepath.Join(d.Path(), "config", "agent.crt")
	if !util.PathExists(agentCert) {
		return nil
	}

	cert, err := localtls.ReadCert(agentCert)
	if err != nil {
		return nil
	}

	return cert
}

// FileSFTPConn returns a connection to the agent SFTP endpoint.
func (d *k7d) FileSFTPConn() (net.Conn, error) {
	if !d.IsRunning() {
		return nil, errors.New("Instance is not running")
	}

	return d.fileSFTPConn()
}

// FileSFTP returns an SFTP connection to the agent endpoint.
func (d *k7d) FileSFTP() (*sftp.Client, error) {
	conn, err := d.FileSFTPConn()
	if err != nil {
		return nil, err
	}

	client, err := sftp.NewClientPipe(conn, conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	go func() {
		_ = client.Wait()
		_ = conn.Close()
	}()

	return client, nil
}

// Exec runs a command inside the guest through the agent.
func (d *k7d) Exec(req api.InstanceExecPost, stdin *os.File, stdout *os.File, stderr *os.File) (instance.Cmd, error) {
	if !d.IsRunning() {
		return nil, errors.New("Instance is not running")
	}

	return d.exec(req, stdin, stdout, stderr)
}

// Render returns info about the instance.
func (d *k7d) Render() (any, any, error) {
	profileNames := make([]string, 0, len(d.profiles))
	for _, profile := range d.profiles {
		profileNames = append(profileNames, profile.Name)
	}

	if d.IsSnapshot() {
		snapState := api.InstanceSnapshot{
			CreatedAt:       d.creationDate,
			Description:     d.description,
			ExpandedConfig:  d.expandedConfig,
			ExpandedDevices: d.expandedDevices.CloneNative(),
			LastUsedAt:      d.lastUsedDate,
			Name:            strings.SplitN(d.name, "/", 2)[1],
			Stateful:        d.stateful,
			Size:            -1,
		}

		snapState.Architecture = d.architectureName
		snapState.Config = d.localConfig
		snapState.Devices = d.localDevices.CloneNative()
		snapState.Ephemeral = d.ephemeral
		snapState.Profiles = profileNames
		snapState.ExpiresAt = d.expiryDate

		return &snapState, d.ETag(), nil
	}

	statusCode := d.statusCode()
	instState := api.Instance{
		ExpandedConfig:  d.expandedConfig,
		ExpandedDevices: d.expandedDevices.CloneNative(),
		Name:            d.name,
		Status:          statusCode.String(),
		StatusCode:      statusCode,
		Location:        d.node,
		Type:            d.Type().String(),
	}

	instState.Description = d.description
	instState.Architecture = d.architectureName
	instState.Config = d.localConfig
	instState.CreatedAt = d.creationDate
	instState.Devices = d.localDevices.CloneNative()
	instState.Ephemeral = d.ephemeral
	instState.LastUsedAt = d.lastUsedDate
	instState.Profiles = profileNames
	instState.Stateful = d.stateful
	instState.Project = d.project.Name

	return &instState, d.ETag(), nil
}

// RenderWithUsage renders the API response including disk usage.
func (d *k7d) RenderWithUsage() (any, any, error) {
	return d.Render()
}

// RenderFull returns all info about the instance.
func (d *k7d) RenderFull() (*api.InstanceFull, any, error) {
	if d.IsSnapshot() {
		return nil, nil, errors.New("RenderFull doesn't work with snapshots")
	}

	base, etag, err := d.Render()
	if err != nil {
		return nil, nil, err
	}

	vmState := api.InstanceFull{Instance: *base.(*api.Instance)}

	vmState.State, err = d.renderState(vmState.StatusCode)
	if err != nil {
		return nil, nil, err
	}

	return &vmState, etag, nil
}

// RenderState returns just state info about the instance.
func (d *k7d) RenderState() (*api.InstanceState, error) {
	return d.renderState(d.statusCode())
}

func (d *k7d) renderState(statusCode api.StatusCode) (*api.InstanceState, error) {
	status := &api.InstanceState{}

	if d.isRunningStatusCode(statusCode) && statusCode != api.Frozen {
		agentState, err := d.agentGetState()
		if err == nil {
			status = agentState
		} else {
			status.Processes = -1
		}
	}

	status.Status = statusCode.String()
	status.StatusCode = statusCode

	pool, err := d.getStoragePool()
	if err == nil {
		rootDiskName, _, err := d.getRootDiskDevice()
		if err == nil {
			usage, err := pool.GetInstanceUsage(d)
			if err == nil {
				status.Disk = map[string]api.InstanceStateDisk{rootDiskName: {Usage: usage.Used, Total: usage.Total}}
			}
		}
	}

	return status, nil
}

// Rename renames the instance. The k7d identity of the instance doesn't change.
func (d *k7d) Rename(newName string, applyTemplateTrigger bool) error {
	if d.localConfig[k7dGroupTree] != "" {
		return errors.New("Manage this prepared VM through its instance group")
	}

	oldName := d.Name()
	ctxMap := logger.Ctx{"newname": newName}

	d.logger.Info("Renaming instance", ctxMap)

	err := instance.ValidName(newName, d.IsSnapshot())
	if err != nil {
		return err
	}

	if d.IsRunning() {
		return errors.New("Renaming of running instance not allowed")
	}

	pool, err := storagePools.LoadByInstance(d.state, d)
	if err != nil {
		return fmt.Errorf("Failed loading instance storage pool: %w", err)
	}

	if d.IsSnapshot() {
		return d.renameSnapshot(pool, newName)
	}

	err = pool.RenameInstance(d, newName, nil)
	if err != nil {
		return fmt.Errorf("Rename instance: %w", err)
	}

	if applyTemplateTrigger {
		err = d.DeferTemplateApply(instance.TemplateTriggerRename)
		if err != nil {
			return err
		}
	}

	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return dbCluster.RenameInstance(ctx, tx.Tx(), d.project.Name, oldName, newName)
	})
	if err != nil {
		d.logger.Error("Failed renaming instance", ctxMap)
		return err
	}

	newFullName := project.Instance(d.Project().Name, newName)
	for _, p := range []struct{ oldPath, newPath string }{
		{d.LogPath(), internalUtil.LogPath(newFullName)},
		{d.RunPath(), internalUtil.RunPath(newFullName)},
	} {
		_ = os.RemoveAll(p.newPath)
		if util.PathExists(p.oldPath) {
			err := os.Rename(p.oldPath, p.newPath)
			if err != nil {
				return err
			}
		}
	}

	d.name = newName

	err = d.UpdateBackupFile()
	if err != nil {
		return err
	}

	d.logger.Info("Renamed instance", ctxMap)

	err = d.state.Authorizer.RenameInstance(d.state.ShutdownCtx, d.project.Name, oldName, newName)
	if err != nil {
		logger.Error("Failed to rename instance in authorizer", logger.Ctx{"old_name": oldName, "new_name": newName, "project": d.project.Name, "error": err})
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceRenamed.Event(d, map[string]any{"old_name": oldName}))

	return nil
}

// Update applies a new configuration. Changes take effect at the next start.
func (d *k7d) Update(args db.InstanceArgs, userRequested bool) error {
	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionUpdate, []operationlock.Action{operationlock.ActionRestart, operationlock.ActionRestore}, false, false)
	if err != nil {
		return fmt.Errorf("Failed to create instance update operation: %w", err)
	}

	defer op.Done(nil)

	reverter := revert.New()
	defer reverter.Fail()

	if args.Architecture == 0 {
		args.Architecture = d.architecture
	}

	if args.Config == nil {
		args.Config = map[string]string{}
	}

	if args.Devices == nil {
		args.Devices = deviceConfig.Devices{}
	}

	if args.Profiles == nil {
		args.Profiles = []api.Profile{}
	}

	if userRequested {
		for _, key := range []string{k7dGroupTree, k7dGroupNode, k7dGroupIndex} {
			if args.Config[key] != d.localConfig[key] {
				return fmt.Errorf("Instance group configuration %q is managed by the server", key)
			}
		}

		err := instance.ValidConfig(d.state.OS, args.Config, false, d.dbType)
		if err != nil {
			return fmt.Errorf("Invalid config: %w", err)
		}

		err = instance.ValidDevices(d.state, d.project, d.Type(), args.Devices, nil)
		if err != nil {
			return fmt.Errorf("Invalid devices: %w", err)
		}
	}

	err = instance.ValidDriverConfigChange(d.localConfig, args.Config)
	if err != nil {
		return err
	}

	oldDescription := d.description
	oldEphemeral := d.ephemeral
	oldExpandedConfig := d.expandedConfig
	oldExpandedDevices := d.expandedDevices
	oldLocalConfig := d.localConfig
	oldLocalDevices := d.localDevices
	oldProfiles := d.profiles
	oldExpiryDate := d.expiryDate

	reverter.Add(func() {
		d.description = oldDescription
		d.ephemeral = oldEphemeral
		d.expandedConfig = oldExpandedConfig
		d.expandedDevices = oldExpandedDevices
		d.localConfig = oldLocalConfig
		d.localDevices = oldLocalDevices
		d.profiles = oldProfiles
		d.expiryDate = oldExpiryDate
	})

	d.description = args.Description
	d.ephemeral = args.Ephemeral
	d.localConfig = args.Config
	d.localDevices = args.Devices
	d.profiles = args.Profiles
	d.expiryDate = args.ExpiryDate

	err = d.expandConfig()
	if err != nil {
		return err
	}

	isRunning := d.IsRunning()

	if !d.IsSnapshot() {
		err = instance.ValidConfig(d.state.OS, d.expandedConfig, true, d.dbType)
		if err != nil {
			return fmt.Errorf("Invalid expanded config: %w", err)
		}

		if userRequested {
			err = instance.ValidDevices(d.state, d.project, d.Type(), d.localDevices, d.expandedDevices)
			if err != nil {
				return fmt.Errorf("Invalid expanded devices: %w", err)
			}
		}

		// Refuse what k7d can't provide before anything changes.
		err = d.checkConfig(oldExpandedConfig, oldExpandedDevices, isRunning)
		if err != nil {
			return err
		}

		// Apply device changes to the stopped VM, such as a new root disk size.
		removeDevices, addDevices, updateDevices, _ := oldExpandedDevices.Update(d.expandedDevices, func(oldDevice deviceConfig.Device, newDevice deviceConfig.Device) []string {
			oldDevType, err := device.LoadByType(d.state, d.Project().Name, oldDevice)
			if err != nil {
				return []string{}
			}

			newDevType, err := device.LoadByType(d.state, d.Project().Name, newDevice)
			if err != nil {
				return []string{}
			}

			return newDevType.UpdatableFields(oldDevType)
		})

		err = d.devicesUpdate(d, removeDevices, addDevices, updateDevices, oldExpandedDevices, isRunning, userRequested)
		if err != nil {
			return err
		}
	}

	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		if d.IsSnapshot() {
			return tx.UpdateInstanceSnapshot(d.id, d.description, d.expiryDate)
		}

		object, err := dbCluster.GetInstance(ctx, tx.Tx(), d.project.Name, d.name)
		if err != nil {
			return err
		}

		object.Description = d.description
		object.Ephemeral = d.ephemeral
		object.ExpiryDate = sql.NullTime{Time: d.expiryDate, Valid: true}

		err = dbCluster.UpdateInstance(ctx, tx.Tx(), d.project.Name, d.name, *object)
		if err != nil {
			return err
		}

		err = dbCluster.UpdateInstanceConfig(ctx, tx.Tx(), int64(object.ID), d.localConfig)
		if err != nil {
			return err
		}

		devices, err := dbCluster.APIToDevices(d.localDevices.CloneNative())
		if err != nil {
			return err
		}

		err = dbCluster.UpdateInstanceDevices(ctx, tx.Tx(), int64(object.ID), devices)
		if err != nil {
			return err
		}

		profileNames := make([]string, 0, len(d.profiles))
		for _, profile := range d.profiles {
			profileNames = append(profileNames, profile.Name)
		}

		return dbCluster.UpdateInstanceProfiles(ctx, tx.Tx(), object.ID, object.Project, profileNames)
	})
	if err != nil {
		return fmt.Errorf("Failed to update database: %w", err)
	}

	err = d.UpdateBackupFile()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("Failed to write backup file: %w", err)
	}

	reverter.Success()

	if userRequested {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceUpdated.Event(d, nil))
	}

	return nil
}

// Delete deletes the instance and the volumes it owns.
func (d *k7d) Delete(force bool, cleanupDependencies bool) error {
	if d.localConfig[k7dGroupTree] != "" {
		return errors.New("Manage this prepared VM through its instance group")
	}

	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionDelete, nil, false, false)
	if err != nil {
		return fmt.Errorf("Failed to create instance delete operation: %w", err)
	}

	defer op.Done(nil)

	if d.IsRunning() {
		return api.StatusErrorf(http.StatusBadRequest, "Instance is running")
	}

	return d.delete(force, cleanupDependencies)
}

// delete deletes the instance without creating an operation lock.
func (d *k7d) delete(force bool, cleanupDependencies bool) error {
	d.logger.Info("Deleting instance")

	if !force && util.IsTrue(d.expandedConfig["security.protection.delete"]) && !d.IsSnapshot() {
		return errors.New("Instance is protected")
	}

	err := d.warningsDelete()
	if err != nil {
		return err
	}

	pool, err := d.getStoragePool()
	if err != nil && !response.IsNotFoundError(err) {
		return err
	} else if pool != nil {
		if d.IsSnapshot() {
			err = pool.DeleteInstanceSnapshot(d, cleanupDependencies, nil)
			if err != nil {
				return err
			}
		} else {
			err := d.deleteSnapshots(func(snapInst instance.Instance) error {
				return snapInst.(*k7d).delete(true, cleanupDependencies)
			})
			if err != nil {
				return fmt.Errorf("Failed deleting instance snapshots: %w", err)
			}

			err = pool.DeleteInstance(d, nil)
			if err != nil {
				return err
			}
		}
	}

	if !d.IsSnapshot() {
		backups, err := d.Backups()
		if err != nil {
			return err
		}

		for _, backup := range backups {
			err = backup.Delete()
			if err != nil {
				return err
			}
		}

		d.devicesRemove(d, cleanupDependencies)

		_ = os.RemoveAll(d.LogPath())
		_ = os.RemoveAll(d.RunPath())
	}

	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.DeleteInstance(ctx, d.Project().Name, d.Name())
	})
	if err != nil {
		d.logger.Error("Failed deleting instance entry", logger.Ctx{"project": d.Project().Name})
		return err
	}

	d.logger.Info("Deleted instance")

	if d.isSnapshot {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceSnapshotDeleted.Event(d, nil))
	} else {
		err = d.state.Authorizer.DeleteInstance(d.state.ShutdownCtx, d.project.Name, d.Name())
		if err != nil {
			logger.Error("Failed to remove instance from authorizer", logger.Ctx{"name": d.Name(), "project": d.project.Name, "error": err})
		}

		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceDeleted.Event(d, nil))
	}

	return nil
}

// deviceStart isn't used: k7d attaches devices only through create_vm at boot.
func (d *k7d) deviceStart(dev device.Device, instanceRunning bool) (*deviceConfig.RunConfig, error) {
	return nil, errK7dUnsupported("Starting a device on a running VM")
}

// deviceStop isn't used: k7d attaches devices only through create_vm at boot.
func (d *k7d) deviceStop(dev device.Device, instanceRunning bool, stopHookNetnsPath string) error {
	return errK7dUnsupported("Stopping a device on a running VM")
}

// qemuView returns a QEMU driver value over the same instance state. The k7d driver uses it only
// for helpers that don't touch QEMU itself: agent certificates and the agent configuration.
func (d *k7d) qemuView() *qemu {
	return &qemu{common: d.common, architectureName: d.architectureName}
}

// Ensure the k7d driver provides the VM interface.
var _ instance.VM = (*k7d)(nil)

// Ensure the k7d driver reports the capabilities it lacks before an operation starts.
var _ instance.CapabilityChecker = (*k7d)(nil)

func (d *k7d) GuestOS() osinfo.OSType {
	return osinfo.Linux
}

func (d *k7d) CreateQcow2Snapshot(devPath string, devName string, snapName string, backingFilename string, stateful bool) error {
	return instance.ErrNotImplemented
}

func (d *k7d) DeleteQcow2Snapshot(devName string, snapshotIndex int, backingFilename string) error {
	return instance.ErrNotImplemented
}

func (d *k7d) RenameQcow2Snapshot(devName string, snapshotIndex int, backingFilename string) error {
	return instance.ErrNotImplemented
}

func (d *k7d) PrepareQcow2Snapshot(diskPath string, devName string) (instance.Qcow2SnapshotSwitch, revert.Hook, error) {
	return instance.Qcow2SnapshotSwitch{}, nil, instance.ErrNotImplemented
}

func (d *k7d) SwitchQcow2Snapshots(switches []instance.Qcow2SnapshotSwitch) error {
	return instance.ErrNotImplemented
}

func (d *k7d) ExportQcow2Block(diskName string, diskIndex int) (func(), string, error) {
	return nil, "", instance.ErrNotImplemented
}

func (d *k7d) ConnectNBD(diskName string, volSize int64, writable bool) (net.Conn, func(), error) {
	return nil, nil, instance.ErrNotImplemented
}

func (d *k7d) ConnectNBDAllDisks(reuse bool) (net.Conn, func(), error) {
	return nil, nil, instance.ErrNotImplemented
}

func (d *k7d) CreateBitmap(deviceNames []string, data api.StorageVolumeBitmapsPost) error {
	return instance.ErrNotImplemented
}

func (d *k7d) DeleteBitmap(deviceName string, bitmapName string) error {
	return instance.ErrNotImplemented
}

func (d *k7d) GetBitmaps(deviceName string) ([]api.StorageVolumeBitmap, error) {
	return nil, instance.ErrNotImplemented
}

func (d *k7d) PortForwardConn(address string, port int) (net.Conn, error) {
	return nil, errK7dUnsupported("Agent port forwarding")
}
func (d *k7d) GetNVRAM() (*uefi.Store, error)   { return nil, errK7dUnsupported("UEFI variables") }
func (d *k7d) SetNVRAM(store *uefi.Store) error { return errK7dUnsupported("UEFI variables") }
func (d *k7d) ResetNVRAM() error                { return errK7dUnsupported("UEFI variables") }
func (d *k7d) QemuArchConfig() (string, string, error) {
	return "", "", errK7dUnsupported("QEMU machine configuration")
}

func (d *k7d) RedirectDiskWrites(devNames []string) (func(), error) {
	return nil, instance.ErrNotImplemented
}
