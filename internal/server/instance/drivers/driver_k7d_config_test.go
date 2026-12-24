package drivers

import (
	"net/http"
	"strings"
	"testing"

	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/shared/api"
)

// isK7dUnsupported reports an errK7dUnsupported error.
func isK7dUnsupported(err error) bool {
	return err != nil && api.StatusErrorCheck(err, http.StatusNotImplemented)
}

func TestK7dParseResources(t *testing.T) {
	res, err := k7dParseResources(map[string]string{})
	if err != nil || res.MemoryMB != 1024 || res.VCPUs != 1 || res.CPUQuota != 0 {
		t.Fatalf("defaults: %+v %v", res, err)
	}

	res, err = k7dParseResources(map[string]string{"limits.cpu": "3", "limits.memory": "1536MiB", "limits.cpu.allowance": "50ms/100ms"})
	if err != nil {
		t.Fatal(err)
	}

	if res.VCPUs != 3 || res.MemoryMB != 1536 || res.CPUQuota != 50000 || res.CPUPeriod != 100000 {
		t.Fatalf("mapped: %+v", res)
	}

	res, err = k7dParseResources(map[string]string{"limits.memory": "2GiB"})
	if err != nil || res.MemoryMB != 2048 {
		t.Fatalf("2GiB: %+v %v", res, err)
	}

	unsupported := []map[string]string{
		{"limits.memory": "50%"},
		{"limits.cpu": "0-3"},
		{"limits.cpu": "1,3"},
		{"limits.cpu.allowance": "50%"},
		{"limits.memory.hugepages": "true"},
		{"limits.cpu.nodes": "0"},
	}

	for _, config := range unsupported {
		_, err := k7dParseResources(config)
		if !isK7dUnsupported(err) {
			t.Errorf("%v: want unsupported, got %v", config, err)
		}
	}

	invalid := []map[string]string{
		{"limits.memory": "64MiB"},
		{"limits.memory": "lots"},
		{"limits.cpu": "0"},
		{"limits.cpu.allowance": "50ms"},
		{"limits.cpu.allowance": "50ms/5s"},
		{"limits.cpu.allowance": "0ms/100ms"},
	}

	for _, config := range invalid {
		_, err := k7dParseResources(config)
		if err == nil || isK7dUnsupported(err) {
			t.Errorf("%v: want invalid, got %v", config, err)
		}
	}
}

func TestK7dCheckLiveConfig(t *testing.T) {
	old := map[string]string{"limits.cpu": "2", "limits.memory": "1GiB", "user.a": "1"}

	allowed := []map[string]string{
		{"limits.cpu": "2", "limits.memory": "1GiB", "user.a": "2"},
		{"limits.cpu": "2", "limits.memory": "1GiB", "user.a": "1", "environment.FOO": "bar", "security.protection.delete": "true"},
		{"limits.cpu": "2", "limits.memory": "1GiB"},
	}

	for _, config := range allowed {
		err := k7dCheckLiveConfig(old, config)
		if err != nil {
			t.Errorf("%v: %v", config, err)
		}
	}

	refused := map[string]map[string]string{
		"limits.cpu":           {"limits.cpu": "4", "limits.memory": "1GiB"},
		"limits.memory":        {"limits.cpu": "2", "limits.memory": "2GiB"},
		"limits.cpu.allowance": {"limits.cpu": "2", "limits.memory": "1GiB", "limits.cpu.allowance": "10ms/100ms"},
	}

	for key, config := range refused {
		err := k7dCheckLiveConfig(old, config)
		if !isK7dUnsupported(err) || !strings.Contains(err.Error(), key) {
			t.Errorf("%s: want unsupported naming the key, got %v", key, err)
		}
	}
}

func TestK7dCheckLiveDevices(t *testing.T) {
	old := deviceConfig.Devices{
		"root": {"type": "disk", "path": "/", "pool": "p"},
		"eth0": {"type": "nic", "network": "n"},
	}

	err := k7dCheckLiveDevices(old, old.Clone())
	if err != nil {
		t.Fatal(err)
	}

	resized := old.Clone()
	resized["root"]["size"] = "20GiB"
	err = k7dCheckLiveDevices(old, resized)
	if !isK7dUnsupported(err) || !strings.Contains(err.Error(), `"root"`) {
		t.Errorf("resize: %v", err)
	}

	removed := old.Clone()
	delete(removed, "eth0")
	err = k7dCheckLiveDevices(old, removed)
	if !isK7dUnsupported(err) || !strings.Contains(err.Error(), `"eth0"`) {
		t.Errorf("remove: %v", err)
	}
}

func TestK7dCheckDevices(t *testing.T) {
	root := deviceConfig.Device{"type": "disk", "path": "/", "pool": "p", "size": "12GiB"}
	nic := deviceConfig.Device{"type": "nic", "network": "incusbr0", "name": "eth0"}

	err := k7dCheckDevices(deviceConfig.Devices{"root": root, "eth0": nic}, nil)
	if err != nil {
		t.Fatal(err)
	}

	err = k7dCheckDevices(deviceConfig.Devices{"root": root}, nil)
	if err != nil {
		t.Fatalf("no NIC: %v", err)
	}

	err = k7dCheckDevices(deviceConfig.Devices{"root": root, "eth0": {"type": "none"}}, nil)
	if err != nil {
		t.Fatalf("masked NIC: %v", err)
	}

	refused := map[string]deviceConfig.Devices{
		`"data"`:       {"root": root, "data": {"type": "disk", "source": "/srv", "path": "/srv"}},
		`"eth1"`:       {"root": root, "eth0": nic, "eth1": {"type": "nic", "network": "incusbr0"}},
		`"enp5s0"`:     {"root": root, "eth0": {"type": "nic", "network": "incusbr0", "name": "enp5s0"}},
		`"hwaddr"`:     {"root": root, "eth0": {"type": "nic", "network": "incusbr0", "hwaddr": "00:16:3e:00:00:01"}},
		`"io.bus"`:     {"root": {"type": "disk", "path": "/", "pool": "p", "io.bus": "nvme"}},
		`"gpu"`:        {"root": root, "gpu0": {"type": "gpu"}},
		`"tpm"`:        {"root": root, "vtpm": {"type": "tpm"}},
		`"limits.max"`: {"root": {"type": "disk", "path": "/", "pool": "p", "limits.max": "10MB"}},
	}

	for want, devices := range refused {
		err := k7dCheckDevices(devices, nil)
		if !isK7dUnsupported(err) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want unsupported naming it, got %v", want, err)
		}
	}

	// A device no VM supports, such as a container-only device from a shared profile, is skipped.
	mixed := deviceConfig.Devices{"root": root, "eth0": nic, "kvm": {"type": "unix-char", "path": "/dev/kvm"}}
	skip := func(name string, dev deviceConfig.Device) bool { return dev["type"] == "unix-char" }

	err = k7dCheckDevices(mixed, skip)
	if err != nil {
		t.Fatalf("mixed profile: %v", err)
	}

	err = k7dCheckDevices(mixed, nil)
	if !isK7dUnsupported(err) {
		t.Fatalf("unskipped unix-char: %v", err)
	}
}
