(instances-k7d)=
# How to run virtual machines with k7d

Incus runs virtual machines with QEMU by default.
A server can also run them with k7d, a lightweight KVM virtual machine monitor that boots VMs in about a second and can live-fork a running VM.
You pick the VM driver per instance with the {config:option}`instance-miscellaneous:vm.driver` key when you create it.

A VM that sets no `vm.driver` always runs on QEMU.
QEMU and k7d VMs run side by side on the same server.

## Prepare the server

k7d runs as its own service next to Incus.
Incus talks to it through its control socket, `/run/k7d/k7d.sock`.

1. Install k7d and start `k7d.service`.
1. Let k7d use the Incus storage pools.
   k7d boots the root disk, kernel and agent disk that live in each instance's storage volume, and a live fork writes the child's disk next to the source's disk.
   Add a systemd drop-in, `/etc/systemd/system/k7d.service.d/incus.conf`:

   ```
   [Service]
   Environment=K7D_HOST_PATH_ROOTS=/var/lib/incus/storage-pools
   ReadWritePaths=/var/lib/incus/storage-pools
   ```

   Then reload and restart k7d:

       systemctl daemon-reload
       systemctl restart k7d.service

1. Restart Incus so it detects k7d, then check that `k7d` appears in the server's drivers:

       incus info | grep -E '^  driver'

   The output lists every operational driver, for example `driver: k7d | lxc | qemu`.

## Prepare an image

k7d boots a kernel directly instead of firmware, so it needs images built for it.
A k7d image is a split VM image:

- The metadata tarball holds `metadata.yaml`, the kernel as `boot/vmlinuz` and the kernel command line as `boot/cmdline`.
  `metadata.yaml` sets the image property {config:option}`image-requirements:requirements.vm_driver` to `k7d`.
- The root file system image is a qcow2 disk with a GPT partition table.
  Partition 1 holds the ext4 root file system, and the kernel command line boots `root=/dev/vda1`.
- To run commands and transfer files, the guest starts `incus-agent` from the read-only disk labelled `incus-agent` that Incus attaches at each start.

A minimal `metadata.yaml`:

```yaml
architecture: x86_64
creation_date: 1765090000
properties:
  architecture: amd64
  description: Ubuntu 24.04 amd64 (k7d)
  os: Ubuntu
  release: noble
  variant: k7d
  requirements.vm_driver: k7d
templates: {}
```

Import the image:

    incus image import meta.tar.xz rootfs.qcow2 --alias ubuntu-24.04-k7d

An image without `requirements.vm_driver` is a QEMU image.
Incus refuses an image built for another VM driver before it creates any volume:

```
Error: Image "<fingerprint>" is built for VM driver "qemu" but the instance uses "k7d"
```

## Launch a VM

Set `vm.driver=k7d` when you create the instance:

    incus launch ubuntu-24.04-k7d v1 -c vm.driver=k7d

Set CPU, memory and root disk size the same way as for any VM, in the instance config or in a profile:

    incus launch ubuntu-24.04-k7d v2 -c vm.driver=k7d -c limits.cpu=2 -c limits.memory=2GiB -d root,size=20GiB

`vm.driver` can't be changed after the instance is created, can't be set in a profile and can't be set on a container.

`incus list` shows the driver in its `VMM` column, after `TYPE`.
A k7d VM reads `VIRTUAL-MACHINE` and `k7d`, a QEMU VM `VIRTUAL-MACHINE` and `qemu`.
To show only the name, state, type, driver and cluster member:

```
$ incus list -c nstvL
┌─────────┬─────────┬─────────────────┬─────┬──────────┐
│  NAME   │  STATE  │      TYPE       │ VMM │ LOCATION │
├─────────┼─────────┼─────────────────┼─────┼──────────┤
│ server  │ RUNNING │ VIRTUAL-MACHINE │ k7d │ member1  │
├─────────┼─────────┼─────────────────┼─────┼──────────┤
│ worker1 │ RUNNING │ VIRTUAL-MACHINE │ k7d │ member1  │
└─────────┴─────────┴─────────────────┴─────┴──────────┘
```

For a VM outside a prepared group, everyday commands work as for any VM: `incus list`, `incus info`, `incus exec`, `incus file`, `incus pause`, `incus resume`, `incus stop`, `incus start`, `incus restart`, `incus rename` and `incus delete`.

## Networking

A standalone networked k7d VM has one NIC, `eth0`, on its own private bridge.
The guest gets `10.200.0.2/24` with MAC address `aa:bb:00:00:00:02` and reaches its gateway at `10.200.0.1`.
A single-VM fork or copy can reuse those addresses on its private bridge.
VMs in a prepared group share a bridge and have distinct addresses in the same subnet.

A NIC device in the instance or a profile attaches that NIC.
k7d attaches the NIC to the standalone or group bridge regardless of the Incus network named on the device.
To launch a VM without a NIC, mask the profile's NIC with a `none` device.

## Use the console and run commands

`incus exec` runs commands through the agent, with a terminal, window resizing, signals and standard input:

    incus exec v1 -- bash

`incus console v1` opens a login session on a guest terminal through the agent.
Press {kbd}`Ctrl+a` {kbd}`q` to detach.
Each attach starts a fresh login, and detaching ends it.

`incus console v1 --show-log` prints the VM's serial log, including kernel boot messages.

## Transfer files

`incus file push` and `incus file pull` work as for any VM, with recursive transfers and the `--mode`, `--uid` and `--gid` options:

    incus file push ./data.bin v1/root/data.bin --mode 0640 --uid 1000 --gid 1001
    incus file pull v1/root/data.bin ./copy.bin

## Live-fork a VM

`incus fork` creates a running copy of a running k7d VM on the same server, in the same project:

    incus fork v1 v1-copy

The child keeps the source's memory, so programs and in-memory data continue in both VMs.
It gets its own root volume, which starts as a copy of the source's disk, and its own private bridge.
The child keeps running when you stop or delete the source.

Fork returns in under a second.
QEMU VMs refuse `incus fork`.

## Fork a group of VMs

Use a group fork to copy cooperating VMs at the same point in time. Create the source VMs in one project on one k7d-capable member. Each VM must be persistent and stopped, with a NIC and a working guest agent. Set the desired vCPU count with `limits.cpu` and leave `limits.cpu.allowance` unset on the VMs and their profiles.

For example, the following commands use project `lab` on member `member1`. The project must have access to the image and a profile with a root disk and NIC. On a cluster, every group command requires the member name in `--target`. On a standalone server, omit `--target`.

```sh
for vm in server worker1 worker2; do
    incus init ubuntu-24.04-k7d "$vm" --vm --project lab --target member1 \
        -c vm.driver=k7d -c limits.cpu=2 -c limits.memory=2GiB -d root,size=20GiB
done
incus fork-group prepare source server worker1 worker2 --project lab --target member1
```

Preparation boots the VMs and assigns their addresses in argument order. Here `server`, `worker1` and `worker2` receive `10.200.0.2`, `10.200.0.3` and `10.200.0.4`. Start the workload after preparation succeeds. For a three-node K3s cluster, the tested Ubuntu 24.04 image contains K3s `v1.32.5+k3s1`, its matching air-gap images and the guest agents. Configure the server on the first VM and join the other two as workers. Check that all three Kubernetes nodes are Ready and renewing their leases.

Fork the running group. Supply a child VM name for each source in the original order.

```sh
incus fork-group fork source copy copy-server copy-worker1 copy-worker2 --project lab --target member1
incus list --project lab
incus exec server --project lab -- k3s kubectl get nodes
incus exec copy-server --project lab -- k3s kubectl get nodes
```

Each child has its own Incus name, UUID and writable root volume. The guests retain the node names, IP addresses, credentials and in-memory state from the checkpoint. The child network isolates those duplicate identities from the source network. Running `kubectl` inside each server VM selects its own API even though both servers use the same guest IP.

Reserve project capacity for every child VM. A prepared source can have one live child group at a time. Delete that child before forking the source again. Use group commands to manage the VM lifecycle while the group exists. You can still list each VM, inspect it and run commands by its Incus name.

```sh
incus fork-group delete copy --project lab --target member1
incus fork-group delete source --project lab --target member1
```

The first command removes all child VMs, their root volumes and their shared network. The source workload keeps running. Use the second command only when you want to dissolve the source group. Incus flushes the source file systems, stops the source VMs and keeps their instances and disks.

## Snapshots, copies and images

These commands apply to standalone k7d VMs:

- `incus snapshot create`, `incus snapshot restore`, `incus snapshot rename` and `incus snapshot delete`.
  A restore keeps the instance's identity.
- `incus copy`, which gives the copy its own identity and private bridge.
  A copy of a running VM pauses the source during the copy.
- `incus publish`, which creates an image that keeps the kernel, command line and `requirements.vm_driver=k7d`, so new VMs launch from it.
- `incus rebuild <image> <instance>`, from an image built for k7d.
  The instance keeps its identity and `vm.driver`.
- `incus export` and `incus import`.
  An import needs no copy of the original image on the target server.

## Move a VM in a cluster

Stop the VM, move it to another member and start it there:

    incus stop v1
    incus move v1 --target member2
    incus start v1

The VM keeps its identity, `vm.driver`, boot files and data.
The members can use separate local storage pools. A running move or live evacuation of a k7d VM requires runtime-state transfer and fails. Default evacuation stops the VM on its original member. To move an ordinary running VM during a planned evacuation, `incus cluster evacuate MEMBER --action=migrate` uses a cold transfer and boots the VM on a compatible member. Its disk data and UUID survive. Processes start with a fresh boot.

If a member and its local storage become unavailable, another member needs an accessible storage replica or backup to recover the data. A member daemon outage has a different outcome when k7d and its storage keep running. The VM can continue on its owning member while Incus reconnects.

Each cluster member reports the drivers it runs.
Incus places a k7d VM only on a member that runs k7d, on create, copy, untargeted move and evacuation.
A `--target` to a member without k7d fails before any data moves:

```
Error: Cluster member "member2" has no operational "k7d" instance driver
```

A member keeps reporting k7d until its Incus restarts, even if `k7d.service` stops.

## Limits

k7d VMs differ from QEMU VMs in these ways:

- A running k7d VM accepts changes only to `user.*`, `environment.*`, `image.*`, `volatile.*`, `snapshots.*`, `boot.*`, `cloud-init.*`, `security.protection.delete` and `cluster.evacuate`.
  Stop the VM to change CPU, memory, disks or NICs.
  Incus refuses any other change before it saves anything, including a profile change that affects a running k7d VM on any cluster member.
- `limits.cpu` takes a CPU count, `limits.memory` an absolute size of at least 128 MiB, and `limits.cpu.allowance` the `<time>ms/<period>ms` form.
  CPU pinning and ranges, percentages, `limits.memory.hugepages` and `limits.cpu.nodes` are refused.
- Devices are limited to the root disk and one NIC named `eth0`.
  A second NIC, extra disks, a NIC MAC address and other device types such as TPM or GPU are refused.
  A profile that also carries container-only devices still works for k7d VMs.
- The VGA console (`incus console --type=vga`) and memory dumps are refused.
- The Incus k7d driver cannot export or import saved runtime state.
  Incus refuses stateful snapshots, stateful stops and live moves of a running k7d VM.
  Stop the VM to copy or move it to another member.
- The k7d service account gets read access to each k7d instance's storage volume, and write access to its directory, through POSIX ACLs.
  The storage pool must support ACLs.
  The `dir` driver on XFS with reflinks is the tested setup, and live fork relies on reflink copies.

## Recover from failures

- **k7d isn't running when Incus starts**: `incus info` doesn't list `k7d`, and creating a k7d VM fails with an error that names k7d, without creating an instance or a volume.
  QEMU VMs keep working, and Incus raises no warning.
  Start `k7d.service`, then restart Incus.
- **The image doesn't boot**: check `incus console <instance> --show-log` for kernel messages.
  A kernel that can't mount its root file system needs the GPT layout described in [Prepare an image](#prepare-an-image).
- **A fork is interrupted**: Incus records each fork in progress.
  When Incus restarts, and before the next fork, it stops an orphaned child VM and removes a partly created child instance.
  Run `incus fork` again.
- **Incus restarts during a group operation.** When k7d keeps running, Incus can reach the VMs of a completed group after `incusd` restarts. Incus reconciles interrupted operations at startup and before another group operation. Check the source VMs, then retry an interrupted fork. An interrupted child deletion continues cleanup. This recovery depends on the live state in the same k7d daemon.
- **An import or move is interrupted**: the source instance stays complete and in charge.
  Run the same `incus import` or `incus move` again.
  The retry removes the partial volume the interrupted attempt left on the target and completes.
