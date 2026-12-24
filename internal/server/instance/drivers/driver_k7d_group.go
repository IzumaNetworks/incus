package drivers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lxc/incus/v7/internal/server/auth"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/instance"
	k7dctl "github.com/lxc/incus/v7/internal/server/instance/drivers/k7d"
	"github.com/lxc/incus/v7/internal/server/instance/operationlock"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/state"
	storagePools "github.com/lxc/incus/v7/internal/server/storage"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/internal/version"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/util"
)

const (
	k7dGroupTree  = "volatile.k7d.tree"
	k7dGroupNode  = "volatile.k7d.node"
	k7dGroupIndex = "volatile.k7d.index"
)

// k7dGroup identifies an Incus group and journals every transition that crosses the native daemon boundary.
type k7dGroup struct {
	Project string
	Name    string
	Tree    string
	Source  string `json:",omitempty"`
	Node    string
	Label   string // A unique caller-supplied label recovers a fork whose native reply was lost.
	Root    bool
	Stage   string
	Members []k7dGroupMember
	Storage *groupStorage `json:",omitempty"`
}

type k7dGroupMember struct {
	Name    string
	UUID    string
	Sandbox string
}

// setOperationResources publishes group membership after authorizing every source instance.
func (g *k7dGroup) setOperationResources(op *operations.Operation, childNames []string) error {
	urls := make([]api.URL, 0, len(g.Members)+len(childNames))
	for _, member := range g.Members {
		urls = append(urls, *api.NewURL().Path(version.APIVersion, "instances", member.Name).Project(g.Project))
	}

	for _, name := range childNames {
		urls = append(urls, *api.NewURL().Path(version.APIVersion, "instances", name).Project(g.Project))
	}

	return op.UpdateResources(map[string][]api.URL{"instances": urls})
}

func groupDir() string { return internalUtil.VarPath("k7d", "groups") }

func groupPath(projectName, name string) string {
	key := sha256.Sum256([]byte(projectName + "\x00" + name))
	return filepath.Join(groupDir(), fmt.Sprintf("%x.json", key))
}

func loadGroup(projectName, name string) (*k7dGroup, error) {
	b, err := os.ReadFile(groupPath(projectName, name))
	if err != nil {
		return nil, err
	}
	var g k7dGroup
	err = json.Unmarshal(b, &g)
	if err != nil {
		return nil, err
	}
	if g.Project != projectName || g.Name != name || g.Tree == "" || len(g.Members) == 0 {
		return nil, errors.New("Invalid k7d group record")
	}
	return &g, nil
}

func syncGroupDir() error {
	dir, err := os.Open(groupDir())
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func (g *k7dGroup) save() error {
	err := os.MkdirAll(groupDir(), 0700)
	if err != nil {
		return err
	}
	path := groupPath(g.Project, g.Name)
	f, err := os.CreateTemp(groupDir(), ".pending-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	err = json.NewEncoder(f).Encode(g)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncGroupDir()
}

func (g *k7dGroup) remove() error {
	err := os.Remove(groupPath(g.Project, g.Name))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncGroupDir()
}

// groupStatus validates the live node and CID before exposing it through instance APIs.
func (d *k7d) groupStatus() api.StatusCode {
	_, live, err := d.client().GroupNodes(d.localConfig[k7dGroupTree])
	if err != nil {
		return api.Error
	}
	cids := live[d.localConfig[k7dGroupNode]]
	i, err := strconv.Atoi(d.localConfig[k7dGroupIndex])
	if err != nil || i < 0 || i >= len(cids) || strconv.FormatUint(cids[i], 10) != d.localConfig[k7dKeyCID] {
		return api.Error
	}
	if util.IsTrue(d.localConfig["volatile.last_state.ready"]) {
		return api.Ready
	}
	return api.Running
}

type groupPermission func(string, auth.Entitlement) error

// K7dGroupOperation coordinates Incus registration, the native checkpoint and retryable cleanup on one member.
func K7dGroupOperation(s *state.State, projectName string, req api.InstanceGroupPost, op *operations.Operation, check func(string, auth.Entitlement) error) error {
	k7dForkLock.Lock()
	defer k7dForkLock.Unlock()
	client := k7dctl.NewClient(k7dSocketPath)
	err := reconcileGroups(s, client)
	if err != nil {
		return fmt.Errorf("Failed reconciling pending instance groups: %w", err)
	}
	switch req.Action {
	case "prepare":
		return prepareGroup(s, client, projectName, req, op, check)
	case "fork":
		return forkGroup(s, client, projectName, req, op, check)
	case "delete":
		g, err := existingGroup(projectName, req.Name)
		if err != nil {
			return err
		}
		for _, m := range g.Members {
			if err = check(m.Name, auth.EntitlementCanEdit); err != nil {
				return err
			}
			if g.Root {
				if err = check(m.Name, auth.EntitlementCanUpdateState); err != nil {
					return err
				}
			}
			inst, err := g.instance(s, m)
			if err != nil {
				return err
			}
			if inst == nil {
				return fmt.Errorf("Group member %q no longer matches its recorded identity", m.Name)
			}
			if !g.Root && util.IsTrue(inst.expandedConfig["security.protection.delete"]) {
				return fmt.Errorf("Instance %q is protected from deletion", m.Name)
			}
		}
		err = g.setOperationResources(op, nil)
		if err != nil {
			return err
		}

		// Pruning a native node also deletes its descendants. Check before committing to deletion.
		nodes, _, err := client.GroupNodes(g.Tree)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			if n.ID == g.Node && len(n.Children) > 0 {
				return errors.New("Delete the child groups before dissolving their source group")
			}
		}
		if g.Root {
			for _, m := range g.Members {
				inst, err := g.instance(s, m)
				if err != nil {
					return err
				}
				if inst == nil {
					return fmt.Errorf("Source member %q unavailable", m.Name)
				}
				if err = inst.agentSync(10 * time.Second); err != nil {
					return fmt.Errorf("Failed flushing source %q: %w", m.Name, err)
				}
			}
		}
		g.Stage = "deleting"
		if err = g.save(); err != nil {
			return err
		}
		return g.cleanup(s, client)
	default:
		return errors.New("Unknown instance group action")
	}
}

func existingGroup(projectName, name string) (*k7dGroup, error) {
	g, err := loadGroup(projectName, name)
	if os.IsNotExist(err) {
		return nil, api.StatusErrorf(http.StatusNotFound, "Instance group %q was not found on this member", name)
	}
	return g, err
}

func groupAvailable(projectName, name string) error {
	_, err := loadGroup(projectName, name)
	if err == nil {
		return api.StatusErrorf(http.StatusConflict, "Instance group %q already exists on this member", name)
	}
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (g *k7dGroup) instance(s *state.State, m k7dGroupMember) (*k7d, error) {
	inst, err := instance.LoadByProjectAndName(s, g.Project, m.Name)
	if err != nil {
		if response.IsNotFoundError(err) {
			return nil, nil
		}
		return nil, err
	}
	d, ok := inst.(*k7d)
	if !ok || d.Location() != s.ServerName || d.localConfig["volatile.uuid"] != m.UUID {
		return nil, nil
	}
	return d, nil
}

func prepareGroup(s *state.State, client *k7dctl.Client, projectName string, req api.InstanceGroupPost, op *operations.Operation, check groupPermission) (err error) {
	if err = groupAvailable(projectName, req.Name); err != nil {
		return err
	}
	if len(req.Members) == 0 || len(req.Members) > 253 {
		return errors.New("A group requires between 1 and 253 networked VMs")
	}
	g := &k7dGroup{Project: projectName, Name: req.Name, Tree: uuid.NewString(), Node: "root", Root: true, Stage: "preparing"}
	var members []*k7d
	var locks []*operationlock.InstanceOperation
	defer func() {
		for _, lock := range locks {
			lock.Done(err)
		}
	}()
	var memoryBytes uint64
	for _, name := range req.Members {
		if err = check(name, auth.EntitlementCanEdit); err != nil {
			return err
		}
		if err = check(name, auth.EntitlementCanUpdateState); err != nil {
			return err
		}
		lock, e := operationlock.Create(projectName, name, op, operationlock.ActionUpdate, false, false)
		if e != nil {
			return e
		}
		locks = append(locks, lock)
		inst, e := instance.LoadByProjectAndName(s, projectName, name)
		if e != nil {
			return e
		}
		d, ok := inst.(*k7d)
		if !ok || d.Location() != s.ServerName || d.IsSnapshot() || d.IsEphemeral() || !d.hasNIC() || d.statusCode() != api.Stopped || d.localConfig[k7dGroupTree] != "" {
			return fmt.Errorf("Member %q must be a stopped, persistent, networked k7d VM on this member", name)
		}
		if err = d.checkDevices(); err != nil {
			return err
		}
		res, e := k7dParseResources(d.expandedConfig)
		if e != nil {
			return e
		}
		if res.CPUQuota != 0 {
			return fmt.Errorf("Group member %q has an unsupported CPU time allowance", name)
		}
		memoryBytes += res.MemoryMB << 20
		members = append(members, d)
	}
	for _, d := range members {
		id, e := d.sandboxID()
		if e != nil {
			return e
		}
		g.Members = append(g.Members, k7dGroupMember{d.name, d.localConfig["volatile.uuid"], id})
	}
	if err = g.reserveStorage(); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, g.cleanup(s, client))
		}
	}()
	var ids []string
	for i, d := range members {
		idx := uint32(i)
		if err = d.VolatileSet(map[string]string{k7dGroupTree: g.Tree, k7dGroupIndex: strconv.Itoa(i)}); err != nil {
			return err
		}
		err = d.start(locks[i], &k7dctl.NetConfig{ClusterID: g.Tree, VMIndex: &idx})
		if err != nil {
			return err
		}
		ids = append(ids, d.localConfig[k7dKeyVMID])
	}
	if err = waitGroupAgents(members); err != nil {
		return err
	}
	// Adoption can tear down a partially prepared source, so it only runs here, before users receive a prepared group.
	node, cids, err := client.AdoptGroup(g.Tree, ids, memoryBytes)
	if err != nil {
		return err
	}
	if node != "root" || len(cids) != len(members) {
		return errors.New("Invalid cluster adoption receipt")
	}
	if err = client.SetGroupProtection(g.Tree, node, true); err != nil {
		return err
	}
	for i, d := range members {
		if err = g.attach(d, i, cids[i]); err != nil {
			return err
		}
	}
	if err = waitGroupAgents(members); err != nil {
		return err
	}
	g.Stage = "ready"
	return g.save()
}

// waitGroupAgents establishes that every guest has initialized vsock and can service a filesystem flush.
func waitGroupAgents(members []*k7d) error {
	deadline := time.Now().Add(90 * time.Second)
	for _, d := range members {
		for {
			err := d.agentSync(5 * time.Second)
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("Waiting for guest agent on %q: %w", d.name, err)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	return nil
}

func (g *k7dGroup) attach(d *k7d, index int, cid uint64) error {
	if err := d.claimCID(cid); err != nil {
		return err
	}
	err := d.VolatileSet(map[string]string{k7dKeyVMID: "", k7dKeyCID: strconv.FormatUint(cid, 10), k7dGroupTree: g.Tree, k7dGroupNode: g.Node, k7dGroupIndex: strconv.Itoa(index), "volatile.last_state.power": instance.PowerStateRunning})
	if err != nil {
		return err
	}
	return d.UpdateBackupFile()
}

func forkGroup(s *state.State, client *k7dctl.Client, projectName string, req api.InstanceGroupPost, op *operations.Operation, check groupPermission) (err error) {
	source, err := existingGroup(projectName, req.Source)
	if err != nil {
		return err
	}
	if !source.Root || source.Stage != "ready" {
		return errors.New("Fork requires a prepared source group")
	}
	if len(req.Children) != len(source.Members) {
		return errors.New("Supply one child name for each source group member")
	}
	if err = groupAvailable(projectName, req.Name); err != nil {
		return err
	}
	g := &k7dGroup{Project: projectName, Name: req.Name, Tree: source.Tree, Source: source.Name, Label: uuid.NewString(), Stage: "forking"}
	var sources []*k7d
	var requests []api.InstancesPost
	var before []map[string]bool
	for i, m := range source.Members {
		if err = check(m.Name, auth.EntitlementCanEdit); err != nil {
			return err
		}
		d, e := source.instance(s, m)
		if e != nil {
			return e
		}
		if d == nil || d.groupStatus() != api.Running && d.groupStatus() != api.Ready {
			return errors.New("All source members must be running on this member")
		}
		name := req.Children[i]
		if err = instance.ValidName(name, false); err != nil {
			return err
		}
		if slices.Contains(req.Children[:i], name) {
			return fmt.Errorf("Duplicate child name %q", name)
		}
		profiles := make([]string, 0, len(d.profiles))
		for _, p := range d.profiles {
			profiles = append(profiles, p.Name)
		}
		config := make(map[string]string)
		for k, v := range d.localConfig {
			if !strings.HasPrefix(k, "volatile.") {
				config[k] = v
			}
		}
		requests = append(requests, api.InstancesPost{Name: name, Type: api.InstanceTypeVM, InstancePut: api.InstancePut{Config: config, Devices: d.localDevices.CloneNative(), Profiles: profiles}})
		path, e := d.volumePath()
		if e != nil {
			return e
		}
		dirs, e := k7dForkDirs(path)
		if e != nil {
			return e
		}
		before = append(before, dirs)
		sources = append(sources, d)
		g.Members = append(g.Members, k7dGroupMember{Name: name, UUID: uuid.NewString()})
	}
	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		for _, r := range requests {
			_, err := tx.GetInstanceID(ctx, projectName, r.Name)
			if err == nil {
				return api.StatusErrorf(http.StatusConflict, "Instance %q exists", r.Name)
			}
			if !response.IsNotFoundError(err) {
				return err
			}
		}
		return project.AllowInstanceBatchCreation(tx, projectName, requests)
	})
	if err != nil {
		return err
	}
	err = source.setOperationResources(op, req.Children)
	if err != nil {
		return err
	}

	if err = g.save(); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, g.cleanup(s, client))
		}
	}()
	// Storage operations can restore the volume mode and mask the daemon ACL. Reapply the
	// narrow fork grant after mounting each source, just before the native capture.
	for _, d := range sources {
		mount, e := d.mount()
		if e != nil {
			return e
		}
		defer func() { _ = d.unmount() }()
		path, e := d.volumePath()
		if e != nil {
			return e
		}
		if err = d.grantDaemonAccess(path, mount.DiskPath); err != nil {
			return err
		}
	}

	node, cids, err := client.ForkGroup(source.Tree, source.Node, g.Label)
	if err != nil {
		return err
	}
	groupFault("group-after-native")
	if node == "" || len(cids) != len(sources) {
		return errors.New("Invalid cluster fork receipt")
	}
	g.Node = node
	if err = g.save(); err != nil {
		return err
	}
	if err = client.SetGroupProtection(g.Tree, g.Node, true); err != nil {
		return err
	}
	for i, d := range sources {
		err = g.registerChild(d, i, cids[i], requests[i], before[i], op)
		if err != nil {
			return err
		}
		groupFault("group-after-register")
	}
	g.Stage = "ready"
	return g.save()
}

func (g *k7dGroup) registerChild(d *k7d, i int, cid uint64, r api.InstancesPost, before map[string]bool, op *operations.Operation) (err error) {
	m := g.Members[i]
	volPath, err := d.volumePath()
	if err != nil {
		return err
	}
	sourceMount, err := d.mount()
	if err != nil {
		return err
	}
	defer func() { _ = d.unmount() }()
	after, err := k7dForkDirs(volPath)
	if err != nil {
		return err
	}
	var forkDisk string
	for dir := range after {
		if before[dir] {
			continue
		}
		candidate := filepath.Join(volPath, dir, "blk0-"+filepath.Base(sourceMount.DiskPath))
		if !util.PathExists(candidate) {
			continue
		}
		if forkDisk != "" {
			return errors.New("More than one new k7d root disk matches this member")
		}
		forkDisk = candidate
	}
	if forkDisk == "" {
		return fmt.Errorf("No native child disk for source %q", d.Name())
	}
	r.Config["volatile.uuid"] = m.UUID
	args := db.InstanceArgs{Project: g.Project, Name: m.Name, Type: d.dbType, Architecture: d.architecture, Description: d.description, BaseImage: d.localConfig["volatile.base_image"], Config: r.Config, Devices: d.localDevices.Clone(), Profiles: d.profiles}
	inst, lock, cleanup, err := instance.CreateInternal(d.state, args, op, true, true, false)
	if err != nil {
		return err
	}
	defer func() { lock.Done(err) }()
	child := inst.(*k7d)
	pool, err := storagePools.LoadByInstance(d.state, child)
	if err != nil {
		cleanup()
		return err
	}
	if err = pool.CreateInstance(child, nil); err != nil {
		cleanup()
		return err
	}
	dst, err := child.mount()
	if err != nil {
		return err
	}
	err = child.adoptForkFiles(volPath, forkDisk, dst.DiskPath)
	if err != nil {
		_ = child.unmount()
		return err
	}
	return g.attach(child, i, cid)
}

func groupFault(point string) {
	if err := os.Remove(k7dForkFaultPath(point)); err == nil {
		os.Exit(1)
	}
}

// cleanup finds native output by its durable identity, including when a daemon reply was lost.
func (g *k7dGroup) cleanup(s *state.State, c *k7dctl.Client) error {
	if g.Stage == "reserving" {
		if err := g.removeStorage(); err != nil {
			return err
		}
		return g.remove()
	}
	nodes, _, err := c.GroupNodes(g.Tree)
	if err != nil && !errors.Is(err, k7dctl.ErrNoSuchTree) {
		return err
	}
	treeExists := err == nil
	for _, n := range nodes {
		matches := g.Root && n.ID == "root" || !g.Root && n.Label == g.Label && g.Label != ""
		if !matches {
			continue
		}
		if len(n.Children) > 0 {
			return errors.New("Refusing to prune a node with dependent groups")
		}
		// Pruning unlinks native disk clones inside each source volume. A later
		// Incus mount can mask the ACL that allowed the original clone.
		if !g.Root {
			source, err := existingGroup(g.Project, g.Source)
			if err != nil {
				return err
			}
			if !source.Root || source.Tree != g.Tree {
				return errors.New("Source checkpoint identity changed")
			}
			for _, m := range source.Members {
				d, err := source.instance(s, m)
				if err != nil {
					return err
				}
				if d == nil {
					return fmt.Errorf("Cannot locate owned source volume for %q", m.Name)
				}
				path, err := d.volumePath()
				if err != nil {
					return err
				}
				if err = d.grantDaemonAccess(path, ""); err != nil {
					return err
				}
			}
		}
		if err = c.SetGroupProtection(g.Tree, n.ID, false); err != nil {
			return err
		}
		if err = c.PruneGroup(g.Tree, n.ID); err != nil {
			return err
		}
		break
	}
	if treeExists && g.Root {
		if err = c.DropGroup(g.Tree); err != nil && !errors.Is(err, k7dctl.ErrNoSuchTree) {
			return err
		}
	}
	var vms []k7dctl.VM
	if g.Root {
		vms, err = c.ListVMs()
		if err != nil {
			return err
		}
	}
	for _, m := range g.Members {
		d, err := g.instance(s, m)
		if err != nil {
			return err
		}
		if d == nil {
			continue
		}
		if g.Root {
			if d.localConfig[k7dGroupTree] != g.Tree {
				continue
			}
			for _, vm := range vms {
				if m.Sandbox != "" && m.Sandbox == vm.SandboxID {
					if err = c.StopVM(vm.VMID); err != nil && !errors.Is(err, k7dctl.ErrNoSuchVM) {
						return err
					}
				}
			}
			err = d.VolatileSet(map[string]string{k7dGroupTree: "", k7dGroupNode: "", k7dGroupIndex: "", k7dKeyVMID: "", k7dKeyCID: "", k7dKeyPaused: "", "volatile.last_state.power": instance.PowerStateStopped, "volatile.last_state.ready": "false"})
			if err != nil {
				return err
			}
			if err = d.unmount(); err != nil {
				return err
			}
			if err = d.UpdateBackupFile(); err != nil {
				return err
			}
		} else {
			if err = d.delete(true, true); err != nil {
				return err
			}
		}
		if g.Stage == "deleting" {
			groupFault("group-after-delete")
		}
	}
	if err = g.removeStorage(); err != nil {
		return err
	}
	return g.remove()
}

func reconcileGroups(s *state.State, c *k7dctl.Client) error {
	entries, err := os.ReadDir(groupDir())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(groupDir(), entry.Name()))
		if err != nil {
			return err
		}
		var g k7dGroup
		if err = json.Unmarshal(data, &g); err != nil {
			return err
		}
		if filepath.Base(groupPath(g.Project, g.Name)) != entry.Name() || g.Tree == "" || len(g.Members) == 0 {
			return errors.New("Invalid group recovery record")
		}
		if g.Stage != "ready" {
			if err = g.cleanup(s, c); err != nil {
				return fmt.Errorf("Recovering group %q: %w", g.Name, err)
			}
		}
	}
	return nil
}

// K7dReconcileGroups cleans up interrupted operations before Incus loads instances for autostart.
func K7dReconcileGroups(s *state.State) {
	k7dForkLock.Lock()
	defer k7dForkLock.Unlock()
	err := reconcileGroups(s, k7dctl.NewClient(k7dSocketPath))
	if err != nil {
		logger.Warn("Failed recovering k7d instance groups", logger.Ctx{"err": err})
	}
}
