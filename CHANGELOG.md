# Changelog

All notable changes to this fork are recorded here, following [Keep a Changelog](https://keepachangelog.com).

## [cricket] - 2026-12-24

### Added

- `incus list` shows a `VMM` column (shorthand `v`) after `TYPE` in the default table, compact and markdown layouts: `vm.driver` from the expanded config, `qemu` when unset, empty for containers.

### Changed

- The default CSV layout stays `ns46tS`, and `--fast`, JSON and YAML output are unchanged; `-c v` adds the column.
- The instance listing and k7d guides document the column, and sample `incus list` output includes it.

## [brookite] - 2026-12-07

### Added

- Add `incus fork-group prepare|fork|delete`, the `instance_group_fork` API extension and the Go client method `ApplyInstanceGroup`.
- Fork a group of k7d VMs on one Incus member at a common checkpoint. Each child has its own Incus identity and writable volume. The children share an isolated native network.
- Journal group ownership so Incus can recover interrupted preparation, registration or deletion. Group operations check source permissions and project limits across the requested members.
- Add lab targets that exercise three-node Kubernetes forks and qualify cross-member moves, evacuation and member rejoin.

### Fixed

- Flush k7d guests through the agent exec protocol and wait for guest readiness during group preparation.
- Use the native network index for group NIC identities and keep k7d NICs out of managed-bridge DHCP records.

## [astana] - 2026-12-07

### Added
- Multi-VMM instance driver registry: dispatch by driver name, a default driver per instance type (`lxc`, `qemu`), per-driver status, and optional interfaces (`instance.Forker`, `instance.CapabilityChecker`, `instance.UpdateChecker`) for driver abilities.
- `vm.driver` instance key (absent means `qemu`, immutable, rejected in profiles and on containers) and `requirements.vm_driver` image property; API extensions `instance_vm_driver` and `instance_fork`.
- k7d VM driver over k7d's control socket: boots k7d images from the instance volume, runs incus-agent over vsock for exec and files, keeps stopped state in Incus.
- `POST /1.0/instances/{name}/fork`, the `InstanceFork` operation, the client `ForkInstance` method and `incus fork`, with crash-safe fork records.
- k7d resource mapping for `limits.cpu`, `limits.cpu.allowance`, `limits.memory`, root disk size and one NIC; interactive console through incus-agent.
- k7d snapshots, restore, copies, rebuild, publish, export and import, and stopped moves between cluster members.
- Driver-aware placement: create, copy, move and evacuation use only members that report the instance's `vm.driver`.
- `doc/howto/instances_k7d.md`.
- `scripts/k7d-lab`: nested lab provisioning and probes, k7d image builder, QEMU/LXC baseline, phase 1, phase 2, storage and cluster acceptance suites, cleanup check, and a lab Makefile with fixture targets.

### Changed
- Console and memory-dump requests fail before an operation starts when the driver lacks the ability.
- Profile updates ask every member holding an instance that uses the profile to check the change before it is saved.
- `docs/pm/features/vmm/k7d.md` gains the driver seam map, the portable storage contract, the saved-state boundary, cluster placement and the acceptance topology.

### Fixed
- A retried import or migration after an interruption reclaims the partial volume and records the interrupted attempt left on that member.
