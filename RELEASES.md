# Releases

## 2026-12-24 — See which hypervisor runs each virtual machine

**New**

- `incus list` shows a VMM column next to TYPE, so you can tell k7d virtual machines from QEMU ones at a glance. Scripts that read the default CSV output see the same fields as before; add `-c v` to include the column.

## 2026-12-07 — Fork a running group of virtual machines

**New**

- You can copy a running cluster of k7d VMs on one Incus member. Prepare the VMs as a group before starting the workload, then use `incus fork-group fork` to copy them together.
- The copy keeps the guest processes and addresses from the checkpoint and gets its own network and writable disks. You can test a change in the copy and delete the child group while the source keeps running.

## 2026-12-07 — Run virtual machines with k7d

**New**
- You can run a virtual machine with k7d instead of QEMU by setting `vm.driver=k7d` when you create it. QEMU stays the default, and both run side by side.
- You can live-fork a running k7d virtual machine with `incus fork`: the copy starts in under a second with the source's memory, its own disk and its own private network.
- k7d virtual machines work with the everyday commands: exec, console, file transfer, pause, rename, snapshots, copies, publish, export and import.
- In a cluster, Incus places k7d virtual machines only on members that run k7d, and you can move a stopped k7d virtual machine to another member.

**Improved**
- Settings a virtual machine can't apply are refused before anything is saved, including profile changes that affect machines on other cluster members.

**Fixed**
- Retrying an interrupted import or move completes instead of failing on leftovers from the first attempt.
