# k7d VM backend proposal

Incus can run Linux VMs with native k7d and live-fork one VM or a prepared group on the same member. Each child appears in `incus list` and has its own writable root disk. QEMU is the default VM backend.

Incus dispatches container instances to LXC and VM instances to the configured VM driver. It stores the VM driver selection and checks each member’s capabilities for placement. The k7d driver uses the daemon’s local control socket. Incus owns instance names, projects, access checks, placement, and lifecycle records. The driver maps each instance to its k7d identity and reconciles that mapping after a restart.

## Command matrix

Difficulty assumes the backend selection and instance mapping are in place. The phase column shows the first milestone for each command.

| Command | Phase | Difficulty | Notes |
| --- | --- | --- | --- |
| `incus list`, `incus info` | 1 | Easy | Use k7d's VM list and status calls. Incus supplies names, projects, and member locations. Populate guest IPs when network state is available. |
| `incus config show`, `incus rename` | 1 | Easy | Read and update Incus metadata. Keep the daemon identity stable across a rename. |
| `incus console --show-log` | 1 | Easy | Return the buffered guest serial output. |
| `incus pause`, `incus resume` | 1 | Easy | Map to k7d's pause and resume calls. |
| `incus init`, `incus launch --vm` | 1 | Medium | Boot Ubuntu 24.04 LTS (amd64) with its matching kernel and ext4 root disk. Prepare storage, networking, and the guest agent before boot. |
| `incus start`, `incus stop`, `incus restart`, `incus delete` | 1 | Medium | Keep disks and instance identity across stop/start. Define graceful shutdown and explicit deletion of resources owned by the instance. |
| `incus exec` | 1 | Medium | Support non-interactive commands through the guest agent. Add interactive terminals and streaming in Phase 2. |
| `incus fork SOURCE CHILD` | 1 | Medium | Invoke the local live fork, register the child, and isolate its network. Roll back partial creation if registration or network setup fails. |
| `incus file pull`, `incus file push` | 2 | Medium | The guest agent provides basic file reads and writes. Add streaming and verify permissions and metadata against Incus expectations. |
| `incus console` | 2 | Medium | Provide interactive serial input and output. Graphical consoles require separate design. |
| `incus snapshot create`, `incus snapshot restore`, `incus copy` | 2 | Medium–hard | Define named checkpoint retention and deletion. Give ordinary copies their own network identity. |
| `incus config set`, `incus profile`, `incus config device` | 2 | Medium–hard | Cover boot-time CPU, memory, disks, and NICs. Advertise supported live updates and reject unsupported requests. |
| `incus rebuild`, `incus publish`, `incus export`, `incus import` | 2 | Hard | Define portable image and backup formats. Verify round trips for disks, guest configuration, and any supported saved runtime state. |
| `incus move --target MEMBER` for a stopped VM | 2 | Medium | Transfer disk and boot configuration, then recreate the VM on a compatible member. |
| `incus move --target MEMBER` for a running VM | 3 | Hard | k7d refuses a running move. Stop the VM before transferring it to a compatible member. |
| `incus cluster evacuate` and member recovery | 3 | Hard | Default evacuation stops the VM locally. Explicit cold migration transfers its disk and restarts the VM. Live evacuation requires transferable runtime state. Member-local storage stays on its owner after a member outage. |
| `incus fork-group prepare`, `fork`, `delete` | 3 | Hard | Prepare co-located VMs, fork them at one checkpoint onto an isolated network, and delete the child group independently. Incus rejects a group with sources on different members. |

## Phase 1 · Single-member VM lifecycle

Use Ubuntu 24.04 LTS (amd64) for the first guest. The upstream builder prepares an ext4 root disk from Canonical’s Ubuntu cloud root filesystem, extracts the matching kernel, and installs the k7 guest agent. Incus accepts an image fingerprint or alias. A fork takes the running source VM and a child name. It reuses the source VM’s booted state and requires no image selection. [k7d Ubuntu image builder](https://github.com/Katakate/k7d/blob/d85d3ede0dbd3873c668ab84f90828ab91443e6b/guest/ubuntu/build-node-image.sh) · [Incus image identifiers](https://linuxcontainers.org/incus/docs/main/image-handling/)

Use native k7d over its local socket. Start with an explicit backend choice and an isolated network. Keep the fork same-member. Verify that source and child both appear in Incus, retain independent disk writes, support basic guest execution, and release their resources on deletion. Repeat the check with an Incus daemon restart and a failed child registration.

## Phase 2 · Instance management and cluster placement

Advertise the backend on each capable member and honor Incus placement, project limits, and device validation. Add local snapshots, copies, backups, and stopped moves. Test a stopped move between two k7d-capable cluster members with separate storage pools. Verify that the instance keeps its Incus identity and comes back with the expected data.

### Acceptance topology

Acceptance runs nested on the physical host cypressLinux, which keeps its own Incus untouched:

| Layer | What runs there |
| --- | --- |
| cypressLinux (host Incus) | VMs `k7d-lab-a` and `k7d-lab-b` with nested KVM, each with a reflink XFS data disk, on the NAT bridge `k7dlab0` (10.77.70.0/24) |
| `k7d-lab-a` (10.77.70.149), `k7d-lab-b` (10.77.70.154) | `k7d.service` and the branch build of Incus (`incus-k7d.service`), clustered as two members with their own `dir` pool `lab` |
| k7d guests | Ubuntu 24.04 VMs (`vm.driver=k7d`). Standalone VMs use 10.200.0.2/24 on private bridges. Each fork group uses its own shared bridge with addresses starting at 10.200.0.2/24. |

Phase 1 cases run against `k7d-lab-a`. Phase 2 storage cases run against `k7d-lab-a`, and cluster cases span both members. `scripts/k7d-lab` holds the provisioning, image builder and acceptance suites, driven by `make -C scripts/k7d-lab`.

## Phase 3 · Coordinated and cross-host operations

### Same-member group fork

Preparation starts stopped, persistent, networked k7d VMs in one project on one member. The caller supplies the member order and starts workloads after preparation. Incus uses the same order for child names and guest addresses. The source and child each have one bridge. The child VMs inherit the source's in-guest IPs and identities and receive separate Incus identities and writable root volumes. See the [group workflow](../../../../doc/howto/instances_k7d.md#fork-a-group-of-vms).

The implementation accepts 1–253 members and requires an operational guest agent on each. It rejects an effective CPU time allowance. The native tree allows twice the source VM count and twice their total configured RAM, a 32 GiB checkpoint disk budget and one level of children. Incus protects the source and live child against eviction. A second live child group needs capacity beyond that budget. Delete the first child before creating another. See the [tree budget](../../../../internal/server/instance/drivers/k7d/tree.go) and [group operations](../../../../internal/server/instance/drivers/driver_k7d_group.go).

The live acceptance suite prepares three Ubuntu 24.04 VMs with the full K3s `v1.32.5+k3s1` air-gap image, two vCPUs and 2 GiB of RAM per VM. It starts the server on 10.200.0.2 and the workers on .3 and .4. Both APIs report three Ready nodes with advancing leases after the fork. Each cluster returns its own value for the same ConfigMap. Separate guest writes, TCP listeners on identical addresses and source checks after child deletion verify disk and network isolation. The [Kubernetes cases](../../../../scripts/k7d-lab/acceptance-phase3-kubernetes.py) run with `make -C scripts/k7d-lab test-acceptance-phase3-kubernetes`.

| Group operation | Live acceptance |
| --- | --- |
| Prepare, fork and delete through Incus | `phase3-topology` verifies membership, addresses and cleanup. `phase3-checkpoint` checks a common cut under a coordinated workload. `phase3-preflight` checks rejection before allocation. |
| Reconcile failure or restart with k7d still running | `phase3-partial`, `phase3-restart`, `phase3-delete-retry` and `phase3-race` exercise partial creation, a daemon restart, interrupted deletion and competing requests. |
| Query each API, write independently and delete the child | `phase3-kube-ready`, `phase3-isolation` and `phase3-source-survives` verify six node leases, separate data and continued source service. |

The [group operation cases](../../../../scripts/k7d-lab/acceptance-phase3-group.py) run with `make -C scripts/k7d-lab test-acceptance-phase3-group`. Completed groups stay reachable across an Incus daemon restart while k7d keeps their live state. A restart of the native daemon or the host falls outside this recovery guarantee.

### Running and stopped moves

The two nested members report the same AMD Ryzen 9 9955HX CPU features, KVM API and Linux kernel. Each owns a separate XFS-backed `dir` pool. With native k7d `d85d3ede`, `incus move VM --target MEMBER` refuses a running k7d VM because the driver lacks saved runtime state. The source keeps its boot ID, a marker in `/run`, its disk contents and its UUID. After a stopped move and start, the destination has one instance, one volume and one native VM. It retains the UUID and disk data and gets a new boot ID.

### Planned evacuation

With a running k7d VM on B and a compatible destination A, `incus cluster evacuate B --action=live-migrate --force` fails its runtime-state transfer. The VM remains running on B with its original boot ID, RAM marker and disk data. If A is already evacuated, the same command reports that it cannot find a cluster member for the VM. B remains the sole owner.

Default evacuation stops the k7d VM on B and keeps its disk there. `incus cluster evacuate B --action=migrate --force` transfers the disk to A and starts the VM. The instance keeps its UUID and disk marker, and a fresh boot clears its RAM marker.

### Member loss and recovery

Member A holds the database leader and voter roles. Member B is a standby. When B's inner Incus daemon stops responding, A stays available and reports B offline. B's native daemon continues running the VM, and only B has its writable disk. When B rejoins, the guest retains its boot ID, RAM marker and disk data.

This test suspends the Incus daemon process. It leaves the host, k7d and its disk operational. The healing path in `cmd/incusd/api_cluster_evacuation.go` skips member-local pools. If the member and its only disk are unavailable, recovery needs the source member, a storage replica or a backup. Loss of the sole database voter has different quorum implications from loss of the standby.

### Cross-member protocol requirements

The native snapshot format records vCPU registers, CPU features, interrupt-controller state and the KVM clock. The native tree commands suspend and reopen checkpoints in a daemon-local directory. A cross-member move needs a transferable checkpoint and a destination that verifies the CPU features, KVM capabilities and device formats. The transfer must synchronize writable disks with the final RAM and device state and resolve the destination's disk and network bindings.

A migration needs one owner throughout cutover. Before commit, cancellation must release the destination reservation and let the source continue. After commit, retry must recover the destination and fence the source from writing to its disks or serving its network identity. The receiver needs a durable acknowledgement that identifies the checkpoint and its owner.

A prepare request for two VMs split between members A and B fails before capture. Each VM keeps its UUID and volume on its original member, and neither native daemon creates a tree. Each native group has one local bridge and one checkpoint tree. A distributed fork needs a capture barrier across members and a policy for packets in flight, such as draining or capturing them. Every member must acknowledge the same cut before Incus exposes a child group. A failed capture must resume all sources and remove the partial children. Children on different members also need an isolated network spanning those members.

The [cross-host acceptance cases](../../../../scripts/k7d-lab/acceptance-phase3-cross-host.py) exercise these paths with disposable instances. Run them with `make -C scripts/k7d-lab test-acceptance-phase3-cross-host`.

## Driver seam

Incus has no plugin loader. Each VMM is a Go type in `internal/server/instance/drivers` that the daemon links in. Paths below are relative to the repository root of the IzumaNetworks fork (Incus 6.17, module `github.com/lxc/incus/v6`).

### Integration approach

The registry dispatches by driver name and keeps a default driver per instance type: `lxc` for containers, `qemu` for VMs. The instance config key `vm.driver` selects the VMM. An absent key means `qemu`. The key is immutable after create and invalid in profiles and on containers. It travels through `instances_config`, backup.yaml, copy, export and migration without a schema change, the same way `volatile.container.oci` (`cmd/incusd/instance.go:234`, `internal/instance/config.go:949`) marks the OCI container flavor. Driver status is per driver name. The VM type is operational when any registered VMM is, and an unavailable secondary VMM reports its reason without an instance-type warning. Abilities that only some VMMs have, such as live fork, are optional Go interfaces that a driver type satisfies, advertised in `Info.Features`. QEMU is the first VMM and k7d the second. A further VMM adds one map entry and one driver file.

### Registry and injection points

- `internal/server/instance/drivers/load.go:26` `instanceDrivers`: name-keyed map of constructors (`lxc`, `qemu`).
- `load.go:62` `load` and `load.go:148` `create`: select `lxcLoad`/`qemuLoad` and `lxcCreate`/`qemuCreate` by `args.Type`, one driver per type. Constructors live at `driver_lxc.go:173,347` and `driver_qemu.go:128,198`.
- `load.go:82` `validDevices`: device validation through a `common` value built from the instance type.
- `load.go:161` `DriverStatuses()`: probes every driver's `Info()` once, caches the result keyed by `instancetype.Type`, and raises `warningtype.InstanceTypeNotOperational` for each failing driver. Two drivers of one type overwrite each other's entry.
- `load.go:50` `init()` fills the function variables `instance.Load`, `instance.ValidDevices` and `instance.Create`, declared at `internal/server/instance/instance_utils.go:52-59`, which avoids an import cycle.

### Interfaces

- `internal/server/instance/instance_interface.go:76` `Instance`: lifecycle (`Start`, `Stop`, `Shutdown`, `Restart`, `Freeze`, `Unfreeze`, `Rebuild`), storage (`Snapshot`, `Restore`, `Export`, `Backups`), config (`Rename`, `Update`, `Delete`), guest I/O (`Exec`, `Console`, `FileSFTPConn`, `FileSFTP`), rendering (`Render*`), migration (`CanMigrate`, `MigrateSend`, `MigrateReceive`) and `Info()`.
- `instance_interface.go:182` `Container` and `:195` `VM`: `AgentCertificate`, `ConsoleLog`, `ConsoleScreenshot`, `DumpGuestMemory`.
- `instance_interface.go:218` `Info`: `Name`, `Version`, `Error`, `Type`, `Features`.
- `internal/server/instance/drivers/driver_common.go:74` `common`: shared base that every driver embeds.

### Status consumers and VM type assertions

Sixteen sites read driver status or assert `instance.VM` outside the drivers package:

`DriverStatuses()` call sites (10):

1. `cmd/incusd/daemon.go:583` `State()` builds `State.InstanceTypes` from the type-keyed map.
2. `cmd/incusd/daemon.go:1109` `init()` records each driver warning.
3. `cmd/incusd/api_1.0.go:350` `api10Get` joins supported drivers into `environment.driver` and `driver_version`.
4. `internal/server/instance/drivers/driver_qemu.go:1664`
5. `driver_qemu.go:2175`
6. `driver_qemu.go:4451`
7. `driver_qemu.go:4865`
8. `driver_qemu.go:9767`
9. `driver_qemu.go:10068` — items 4 to 9 read `DriverStatuses()[instancetype.VM].Info` for QEMU features.
10. `internal/server/instance/drivers/util.go:77` `GetClusterCPUFlags` reads the VM entry's CPU flags.

`InstanceTypes` uses (3), with the field declared at `internal/server/state/state.go:71`:

11. `cmd/incusd/daemon.go:606` sets it in `State()`.
12. `cmd/incusd/daemon.go:1251` enables the vsock listener when the VM type is operational.
13. `internal/server/instance/instance_utils.go:718` `CreateInternal` rejects an unsupported instance type.

`instance.VM` type assertions outside `internal/server/instance/drivers` (3):

14. `cmd/incusd/instance_debug.go:93` `instanceDebugMemoryGet` calls `DumpGuestMemory`.
15. `cmd/incusd/instance_console.go:715` `instanceConsoleLogGet` calls `ConsoleScreenshot` (VGA) or `ConsoleLog`.
16. `cmd/incusd/api_vsock.go:46` reads `AgentCertificate` for a guest agent that connects over vsock.

The count comes from these commands, run at the repository root:

```sh
grep -rn --include='*.go' 'DriverStatuses()' . | grep -v 'func DriverStatuses' | wc -l        # 10
grep -rnw --include='*.go' 'InstanceTypes' . | grep -v 'internal/server/state/state.go' | wc -l # 3
grep -rn --include='*.go' '\.(instance\.VM)' . | grep -v 'internal/server/instance/drivers/' | wc -l # 3
```

### Other QEMU-only call sites

- `internal/server/scriptlet/qemu.go`: the `QEMURun` scriptlet hook imports `drivers/qmp` and `drivers/cfg`.
- `internal/server/apparmor/instance.go:12`: imports `drivers/edk2` for firmware paths.
- `cmd/incusd/api_cluster_group.go:934`: calls `instanceDrivers.GetClusterCPUFlags`.
- `cmd/incusd/instance_console.go:511`: allows a VGA console only for `instancetype.VM`.
- `driver_qemu.go:9013` `getVsockID`, `:9033` `acquireVsockID` and `:9082` `nextVsockID`: QEMU takes guest CIDs from Incus and stores them in `volatile.vsock_id`. `internal/server/db/instances.go:827` `GetLocalInstanceWithVsockID` maps a connecting CID back to an instance for `api_vsock.go`.

### Placement and storage

- `internal/server/db/node.go:1085` `GetCandidateMembers` filters members by architecture and cluster group. Callers: `cmd/incusd/instances_post.go:1208` (create), `cmd/incusd/instance_post.go:316` (move), `cmd/incusd/api_cluster_evacuation.go:564`, `cmd/incusd/api_cluster_rebalance.go:341` and `internal/server/scriptlet/instance_placement.go:288`. Per-driver capability joins this filter.
- `internal/server/storage/backend.go:1746` `CreateInstanceFromImage` unpacks VM images through `internal/server/storage/utils.go:575` `ImageUnpack` into the root block volume. Snapshots, copies, backups and migration go through `backend.go:3009` `CreateInstanceSnapshot`, `:3229` `RestoreInstanceSnapshot`, `:999` `CreateInstanceFromCopy`, `:2665` `BackupInstance` and `:2503` `MigrateInstance`.
- Config validation: `internal/server/instance/instance_utils.go:80` `ValidConfig` for instances, and `cmd/incusd/profiles.go:352` and `cmd/incusd/profiles_utils.go:29` for profiles, which is where `vm.driver` is rejected.

### Portable storage contract

A k7d instance is whole in its Incus storage volume and its Incus config. The volume holds the root disk (`root.img`), the boot files (`boot/vmlinuz`, `boot/cmdline`), `metadata.yaml`, the image templates, the agent certificates and the agent config disk (`k7d-config.img`). k7d keeps no state for a stopped VM: every start hands it these paths. Each storage path copies the volume's file system part and its block part together, so each path carries the boot files:

| Path | How the boot files travel | Identity |
| --- | --- | --- |
| `incus snapshot create`, `restore`, `rename`, `delete` | The snapshot volume copies the file system part and `root.img`. A running guest syncs its file systems through the agent and k7d pauses its vCPUs during the copy. A restore stops a running VM, restores the volume, takes the snapshot's config and starts the VM again. | Restore keeps `volatile.uuid` and the sandbox ID. |
| `incus copy` | `CreateInstanceFromCopy` copies the volume. A running source pauses during the copy. | The copy drops `volatile.*`, so it gets its own UUID, sandbox ID and private bridge, and its own `vm.driver`. Copies run side by side, each reaching its own gateway. |
| `incus publish` | `Export` writes `metadata.yaml` with `requirements.vm_driver=k7d`, `boot/`, the templates and the root disk as qcow2. | A launch from the published image selects k7d. |
| `incus rebuild` | Rebuild replaces the root disk and boot files from an image whose `requirements.vm_driver` is `k7d`. It refuses other images and `--empty`. | Rebuild keeps the UUID, sandbox ID and `vm.driver`. |
| `incus export`, `incus import` | The backup tarball holds the volume's file system part (with `boot/`) and `virtual-machine.img`, and `backup.yaml` holds the config with `vm.driver`. An import needs no image on the target. | Import keeps the UUID. When the original still exists on the same server, the import gets a fresh sandbox ID. |
| `incus move --target` (stopped) | Migration sends the file system part and the block part to the target member's own pool. | The instance keeps its UUID, sandbox ID and `vm.driver`. |

Incoming transfers are retry-safe. `CreateInstanceFromBackup` and `CreateInstanceFromMigration` mark an instance volume under `/var/lib/incus/storage-incoming` until the transfer completes. When incusd dies mid-transfer, the next import or receive of the same instance into the same pool deletes the partial volume (and, for a receive, this member's volume records) and logs `Reclaimed the volume of an interrupted instance transfer`. A move interrupted this way leaves the source instance authoritative and healthy on its member. A volume with a database record and no marker stays untouched.

### Saved runtime state

The Incus k7d driver supports local coordinated fork but lacks a portable runtime-state transfer. Its stateful capability check refuses stateful snapshots (`incus snapshot create --stateful`), stateful stops and starts, and live moves of a running k7d VM before it creates an operation. The CLI requests a live transfer for a running instance. Stop a k7d VM before copying or moving it to another member. Snapshot restore of a stateful snapshot and live migration receive are refused in the driver as well.

### Cluster placement

Each member advertises the instance drivers it has operational in `GET /1.0` `environment.driver`, probed when incusd starts. A member whose k7d service stops keeps advertising k7d until its incusd restarts. Placement asks each candidate member over the cluster API:

- Create, copy and untargeted move keep only candidates that advertise the instance's `vm.driver`. A copy uses its source's driver. When no candidate has the driver, the request fails with `No eligible cluster member has an operational "k7d" instance driver`.
- `--target` to a member without the driver fails with `Cluster member "<name>" has no operational "k7d" instance driver` before any instance, volume or transfer exists.
- Evacuation places k7d instances only on members that advertise k7d.
- A VM that names no driver keeps upstream placement. An unknown `vm.driver` value skips the filter and instance validation refuses it.

Project limits apply to k7d instances as to any instance, targeted or not.

A profile change is checked against every instance using the profile before it is saved. Each member checks its own instances through `POST /internal/profile-check` (`cmd/incusd/profiles_check.go`), because a driver's check depends on the instance's running state on that member. A change a running k7d VM on another member refuses, such as `limits.memory`, fails without changing the profile.

### Command matrix mapping

| Command | Phase | Instance methods | API handler | CLI |
| --- | --- | --- | --- | --- |
| `incus list`, `incus info` | 1 | `Render`, `RenderFull`, `RenderState`, `IsRunning`, `Info` | `instancesGet` (`cmd/incusd/instances_get.go:196`), `instanceGet` (`instance_get.go:101`), `instanceState` (`instance_state.go:69`) | `cmd/incus/list.go`, `info.go` |
| `incus config show`, `incus rename` | 1 | `Render`, `Rename` | `instanceGet`, `instancePost` (`instance_post.go:76`) | `config.go`, `rename.go`, `move.go` |
| `incus console --show-log` | 1 | `VM.ConsoleLog` | `instanceConsoleLogGet` (`instance_console.go:633`), `instanceConsoleLogDelete` (`:793`) | `console.go` |
| `incus pause`, `incus resume` | 1 | `Freeze`, `Unfreeze` | `instanceStatePut` (`instance_state.go:138`) → `doInstanceStatePut` (`:222`) | `action.go` |
| `incus init`, `incus launch --vm` | 1 | `instance.Create` → driver create, `Start` | `instancesPost` (`instances_post.go:937`) → `instanceCreateFromImage` (`instance.go:137`) | `create.go`, `launch.go` |
| `incus start`, `stop`, `restart`, `delete` | 1 | `Start`, `Stop`, `Shutdown`, `Restart`, `Delete` | `instanceStatePut`, `instanceDelete` (`instance_delete.go:46`) | `action.go`, `delete.go` |
| `incus exec` | 1 | `Exec` | `instanceExecPost` (`instance_exec.go:553`) | `exec.go` |
| `incus fork SOURCE CHILD` | 1 | `Fork` | `POST /1.0/instances/{name}/fork` (`instance_fork` extension) | `fork.go` |
| `incus file pull`, `push` | 2 | `FileSFTPConn`, `FileSFTP` | `instanceFileHandler` (`instance_file.go:31`), `instanceSFTPHandler` (`instance_sftp.go:40`) | `file.go` |
| `incus console` | 2 | `Console` | `instanceConsolePost` (`instance_console.go:452`) | `console.go` |
| `incus snapshot create`, `restore`, `incus copy` | 2 | `Snapshot`, `Restore`, `Snapshots`, driver create from copy | `instanceSnapshotsPost` (`instance_snapshot.go:236`), `snapshotPut` (`:461`), `instancesPost` → `instanceCreateAsCopy` (`instance.go:327`) | `snapshot.go`, `copy.go` |
| `incus config set`, `profile`, `config device` | 2 | `Update`, `ReloadDevice`, `instance.ValidDevices` | `instancePut` (`instance_put.go:63`), `instancePatch` (`instance_patch.go:59`), profile handlers | `config.go`, `profile.go` |
| `incus rebuild`, `publish`, `export`, `import` | 2 | `Rebuild`, `Export`, `Backups`, `UpdateBackupFile` | `instanceRebuildPost` (`instance_rebuild.go:60`), `imagesPost` (`images.go:1105`), `instanceBackupsPost` (`instance_backup.go:211`), `instanceBackupExportGet` (`:646`), `createFromBackup` (`instances_post.go:644`) | `rebuild.go`, `publish.go`, `export.go`, `import.go` |
| `incus move --target` (stopped) | 2 | `CanMigrate`, `MigrateSend`, `MigrateReceive` | `instancePost` → `migrateInstance` (`instance_post.go:542`) | `move.go` |
| `incus fork-group` (prepare, fork, delete) | 3 | `K7dGroupOperation` | `POST /1.0/instance-groups` (`cmd/incusd/instance_group.go`) | `fork_group.go` |
| `incus move --target` (running) | 3 | `CheckCapability`, `MigrateSend`, `MigrateReceive` | `instancePost` (`cmd/incusd/instance_post.go`) | `move.go` |
| `incus cluster evacuate`, `restore` | 3 | `CanMigrate`, `MigrateSend`, `MigrateReceive` | `clusterNodeStatePost`, `evacuateClusterMember`, `restoreClusterMember` | `cluster.go` |

The Go client methods sit in `client/incus_instances.go` (`CreateInstance`, `UpdateInstanceState`, `ExecInstance`, `GetInstanceConsoleLog`). API extensions append to `APIExtensions` in `internal/version/api.go:23`.

### k7d-specific risks

- **vsock CID collision.** QEMU guests take CIDs from Incus (`nextVsockID`, recorded in `volatile.vsock_id`). k7d allocates its own CIDs (`crates/k7d/src/vsock.rs` `allocate_cid`) from the same host CID space. Without coordination, a QEMU VM and a k7d VM on one member can claim the same CID. The k7d driver records the CID k7d assigns in `volatile.vsock_id` so `GetLocalInstanceWithVsockID` and the QEMU allocator see it, and start fails on a conflict.
- **Incus owns the stopped state.** k7d `stop_vm` shuts a VM down and forgets it. The root disk, kernel, initrd and boot configuration live in the instance's Incus volumes. Each start issues `create_vm` with those host paths, and a volatile key records the k7d `vm_id` for the current boot only. After an Incus restart the driver reconciles that key against `list_vms`.

### Incus 7.7 reference differences

Upstream v7.7.0 has the same seam: the two-entry `instanceDrivers` map, type-keyed `load` and `create`, and `DriverStatuses()` keyed by `instancetype.Type`. It differs in these ways:

- Module path `github.com/lxc/incus/v7`.
- `create` takes `partialDeviceValidation bool` and passes it to `lxcCreate` and `qemuCreate`.
- `instance.VM` adds `GetNVRAM`, `SetNVRAM`, `ResetNVRAM` and `QemuArchConfig`.
- `instance.Instance` adds `HasDependentDisk`, `ForEachDependentDiskType`, the qcow2 snapshot methods, `ExportQcow2Block`, `ConnectNBD`, `ConnectNBDAllDisks`, `UpdateDevices`, `PortForwardConn`, `GuestOS`, `MACPattern` and the bitmap methods. `Restore` takes `diskOnly`, `Delete` takes `cleanupDependencies`, `Console` returns `chan struct{}`, and `RenderFull`, `RenderState` and `Metrics` take no host interfaces. A k7d driver ported to 7.7 implements or stubs each of these.

## Source references

- [Incus 7.7 instance driver dispatch](https://github.com/lxc/incus/blob/v7.7.0/internal/server/instance/drivers/load.go)
- [Incus 7.7 instance interface](https://github.com/lxc/incus/blob/v7.7.0/internal/server/instance/instance_interface.go)
- [k7d control API](https://github.com/Katakate/k7d/blob/d85d3ede0dbd3873c668ab84f90828ab91443e6b/crates/k7d/src/control.rs)
- [k7d guest agent](https://github.com/Katakate/k7d/blob/d85d3ede0dbd3873c668ab84f90828ab91443e6b/gym/agent.py)
