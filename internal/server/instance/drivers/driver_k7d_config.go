package drivers

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	internalInstance "github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/device"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/util"
)

// k7d boots each VM from the parameters of one create_vm call: vCPU count, memory size, an
// optional host CFS quota for the vCPU threads, raw virtio-blk disks and at most one NIC on a
// private k7d bridge. It changes none of them while the VM runs. The k7d driver maps Incus
// configuration onto those parameters at each start and refuses, before anything is saved,
// configuration that it can't map and changes that a running VM can't take.

// k7dLiveKeys are the configuration keys a running k7d VM accepts changes to.
var k7dLiveKeys = []string{"cluster.evacuate", "security.protection.delete"}

// k7dLiveKeyPrefixes are the configuration key prefixes a running k7d VM accepts changes to.
// None of them changes the running VM.
var k7dLiveKeyPrefixes = []string{"boot.", "cloud-init.", "environment.", "image.", "snapshots.", "user.", "volatile."}

// k7dRootDiskKeys are the root disk properties k7d honors.
var k7dRootDiskKeys = []string{"type", "path", "pool", "size", "size.state", "boot.priority"}

// k7dNICKeys are the NIC properties k7d honors. The NIC always joins the VM's private k7d bridge,
// whatever Incus network the NIC names.
var k7dNICKeys = []string{"type", "name", "network", "nictype", "parent", "boot.priority"}

// k7dGuestNIC is the guest's name for its only NIC (the kernel command line sets net.ifnames=0).
const k7dGuestNIC = "eth0"

// k7dGuestMAC is the MAC address k7d gives the NIC of VM index 0 on its private bridge.
const k7dGuestMAC = "aa:bb:00:00:00:02"

// k7dResources holds the create_vm resource parameters.
type k7dResources struct {
	// MemoryMB is the guest RAM in MiB.
	MemoryMB uint64

	// VCPUs is the guest vCPU count.
	VCPUs uint32

	// CPUQuota and CPUPeriod are the host CFS quota and period in microseconds; 0 is uncapped.
	CPUQuota  uint64
	CPUPeriod uint64
}

// k7dParseResources maps the CPU and memory limits of an expanded configuration onto k7d.
func k7dParseResources(config map[string]string) (*k7dResources, error) {
	res := &k7dResources{MemoryMB: 1024, VCPUs: 1}

	memory := config["limits.memory"]
	if memory != "" {
		if strings.HasSuffix(memory, "%") {
			return nil, errK7dUnsupported("A percentage in limits.memory")
		}

		bytes, err := units.ParseByteSizeString(memory)
		if err != nil {
			return nil, fmt.Errorf("Invalid limits.memory: %w", err)
		}

		res.MemoryMB = uint64(bytes / 1024 / 1024)
		if res.MemoryMB < 128 {
			return nil, fmt.Errorf("Invalid limits.memory %q: a k7d VM needs at least 128MiB", memory)
		}
	}

	cpu := config["limits.cpu"]
	if cpu != "" {
		count, err := strconv.ParseUint(cpu, 10, 32)
		if err != nil {
			return nil, errK7dUnsupported("A CPU set or range in limits.cpu")
		}

		if count == 0 {
			return nil, errors.New("Invalid limits.cpu: a k7d VM needs at least one vCPU")
		}

		res.VCPUs = uint32(count)
	}

	allowance := config["limits.cpu.allowance"]
	if allowance != "" {
		if strings.HasSuffix(allowance, "%") {
			return nil, errK7dUnsupported("A percentage in limits.cpu.allowance (use a hard quota such as 50ms/100ms)")
		}

		quota, period, ok := strings.Cut(allowance, "/")
		if !ok {
			return nil, fmt.Errorf("Invalid limits.cpu.allowance %q", allowance)
		}

		quotaDuration, err := time.ParseDuration(quota)
		if err != nil || quotaDuration < time.Millisecond {
			return nil, fmt.Errorf("Invalid limits.cpu.allowance quota %q", quota)
		}

		periodDuration, err := time.ParseDuration(period)
		if err != nil || periodDuration < time.Millisecond || periodDuration > time.Second {
			return nil, fmt.Errorf("Invalid limits.cpu.allowance period %q", period)
		}

		res.CPUQuota = uint64(quotaDuration.Microseconds())
		res.CPUPeriod = uint64(periodDuration.Microseconds())
	}

	if util.IsTrue(config["limits.memory.hugepages"]) {
		return nil, errK7dUnsupported("limits.memory.hugepages")
	}

	if config["limits.cpu.nodes"] != "" {
		return nil, errK7dUnsupported("limits.cpu.nodes")
	}

	return res, nil
}

// k7dCheckLiveConfig refuses changes a running k7d VM can't take.
func k7dCheckLiveConfig(oldConfig map[string]string, newConfig map[string]string) error {
	keys := make([]string, 0, len(oldConfig)+len(newConfig))
	for key := range oldConfig {
		keys = append(keys, key)
	}

	for key := range newConfig {
		if _, ok := oldConfig[key]; !ok {
			keys = append(keys, key)
		}
	}

	slices.Sort(keys)

	for _, key := range keys {
		if oldConfig[key] == newConfig[key] {
			continue
		}

		if slices.Contains(k7dLiveKeys, key) || slices.ContainsFunc(k7dLiveKeyPrefixes, func(prefix string) bool { return strings.HasPrefix(key, prefix) }) {
			continue
		}

		return errK7dUnsupported(fmt.Sprintf("Changing %q on a running VM", key))
	}

	return nil
}

// k7dCheckLiveDevices refuses device changes on a running k7d VM.
func k7dCheckLiveDevices(oldDevices deviceConfig.Devices, newDevices deviceConfig.Devices) error {
	removeDevices, addDevices, updateDevices, _ := oldDevices.Update(newDevices, nil)
	for _, devices := range []deviceConfig.Devices{removeDevices, addDevices, updateDevices} {
		changed := devices.Sorted()
		if len(changed) > 0 {
			return errK7dUnsupported(fmt.Sprintf("Changing device %q on a running VM", changed[0].Name))
		}
	}

	return nil
}

// k7dCheckDevices refuses devices k7d can't provide. skip reports devices that no VM supports
// (such as container-only devices from a profile shared with containers); every VM driver
// ignores those.
func k7dCheckDevices(devices deviceConfig.Devices, skip func(name string, dev deviceConfig.Device) bool) error {
	nic := ""

	for _, entry := range devices.Sorted() {
		if skip != nil && skip(entry.Name, entry.Config) {
			continue
		}

		var allowed []string

		switch entry.Config["type"] {
		case "none":
			// A none device masks a profile device of the same name.
			continue
		case "disk":
			if !internalInstance.IsRootDiskDevice(entry.Config) {
				return errK7dUnsupported(fmt.Sprintf("Disk device %q (k7d attaches only the root disk)", entry.Name))
			}

			allowed = k7dRootDiskKeys
		case "nic":
			if nic != "" {
				return errK7dUnsupported(fmt.Sprintf("A second NIC (%q next to %q)", entry.Name, nic))
			}

			nic = entry.Name

			name := entry.Config["name"]
			if name != "" && name != k7dGuestNIC {
				return errK7dUnsupported(fmt.Sprintf("NIC name %q (the guest names its NIC %q)", name, k7dGuestNIC))
			}

			allowed = k7dNICKeys
		default:
			return errK7dUnsupported(fmt.Sprintf("Device %q of type %q", entry.Name, entry.Config["type"]))
		}

		keys := make([]string, 0, len(entry.Config))
		for key := range entry.Config {
			keys = append(keys, key)
		}

		slices.Sort(keys)

		for _, key := range keys {
			if slices.Contains(allowed, key) || strings.HasPrefix(key, "initial.") {
				continue
			}

			return errK7dUnsupported(fmt.Sprintf("Property %q of %s device %q", key, entry.Config["type"], entry.Name))
		}
	}

	return nil
}

// checkDevices rejects devices the k7d driver can't provide.
func (d *k7d) checkDevices() error {
	return k7dCheckDevices(d.expandedDevices, func(name string, dev deviceConfig.Device) bool {
		err := device.Validate(d, d.state, name, dev.Clone(), false)
		return errors.Is(err, device.ErrUnsupportedDevType)
	})
}

// checkConfig checks the instance's expanded configuration and devices against what k7d
// provides. When the VM runs, it also refuses changes from the old expanded configuration and
// devices that a running VM can't take.
func (d *k7d) checkConfig(oldExpandedConfig map[string]string, oldExpandedDevices deviceConfig.Devices, running bool) error {
	_, err := k7dParseResources(d.expandedConfig)
	if err != nil {
		return err
	}

	err = d.checkDevices()
	if err != nil {
		return err
	}

	if !running {
		return nil
	}

	err = k7dCheckLiveConfig(oldExpandedConfig, d.expandedConfig)
	if err != nil {
		return err
	}

	return k7dCheckLiveDevices(oldExpandedDevices, d.expandedDevices)
}

// CheckUpdate refuses instance arguments the k7d driver can't apply, without changing anything.
func (d *k7d) CheckUpdate(args db.InstanceArgs) error {
	if d.IsSnapshot() {
		return nil
	}

	candidate := &k7d{common: d.common, architectureName: d.architectureName}
	candidate.localConfig = args.Config
	candidate.localDevices = args.Devices
	candidate.profiles = args.Profiles

	err := candidate.expandConfig()
	if err != nil {
		return err
	}

	err = instance.ValidConfig(d.state.OS, candidate.expandedConfig, true, d.dbType)
	if err != nil {
		return fmt.Errorf("Invalid expanded config: %w", err)
	}

	return candidate.checkConfig(d.expandedConfig, d.expandedDevices, d.IsRunning())
}

// Ensure the k7d driver checks profile changes before they are saved.
var _ instance.UpdateChecker = (*k7d)(nil)
