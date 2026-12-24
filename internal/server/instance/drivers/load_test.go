package drivers

import (
	"errors"
	"maps"
	"strings"
	"testing"

	internalInstance "github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/revert"
)

// stubInstance is a minimal instance driver used to exercise the registry.
// Methods not overridden here panic through the nil embedded interface.
type stubInstance struct {
	instance.Instance

	name   string
	info   instance.Info
	config map[string]string
}

func (s *stubInstance) Info() instance.Info { return s.info }

func (s *stubInstance) Name() string { return s.name }

func (s *stubInstance) LocalConfig() map[string]string { return s.config }

// stubDriver records the calls the registry dispatches to one stub driver.
type stubDriver struct {
	name    string
	typ     instancetype.Type
	err     error
	loads   int
	creates int
}

func (d *stubDriver) info() instance.Info {
	info := instance.Info{Name: d.name, Type: d.typ, Version: "1.0-" + d.name, Error: d.err, Features: map[string]any{}}
	if d.err != nil {
		info.Version = ""
	}

	return info
}

func (d *stubDriver) entry() instanceDriver {
	return instanceDriver{
		instanceType: d.typ,
		new:          func() instance.Instance { return &stubInstance{name: d.name, info: d.info()} },
		load: func(s *state.State, args db.InstanceArgs, p api.Project) (instance.Instance, error) {
			d.loads++
			return &stubInstance{name: args.Name, info: d.info(), config: args.Config}, nil
		},
		create: func(s *state.State, args db.InstanceArgs, p api.Project, partialDeviceValidation bool, op *operations.Operation) (instance.Instance, revert.Hook, error) {
			d.creates++
			return &stubInstance{name: args.Name, info: d.info(), config: args.Config}, func() {}, nil
		},
	}
}

// withDrivers replaces the registry with the given stub drivers for the duration of the test.
func withDrivers(t *testing.T, stubs ...*stubDriver) {
	t.Helper()

	savedDrivers := maps.Clone(instanceDrivers)
	driverStatusesMu.Lock()
	savedStatuses := driverStatuses
	driverStatuses = nil
	driverStatusesMu.Unlock()

	instanceDrivers = map[string]instanceDriver{}
	for _, stub := range stubs {
		instanceDrivers[stub.name] = stub.entry()
	}

	t.Cleanup(func() {
		instanceDrivers = savedDrivers
		driverStatusesMu.Lock()
		driverStatuses = savedStatuses
		driverStatusesMu.Unlock()
	})
}

// TestDriverRegistryThird covers vmm-registry-third: a third VM driver added through the
// registry is reached by create and load with no change to the dispatch code.
func TestDriverRegistryThird(t *testing.T) {
	qemuStub := &stubDriver{name: "qemu", typ: instancetype.VM}
	third := &stubDriver{name: "stubvmm", typ: instancetype.VM}
	withDrivers(t, &stubDriver{name: "lxc", typ: instancetype.Container}, qemuStub, third)

	args := db.InstanceArgs{Name: "v1", Type: instancetype.VM, Config: map[string]string{internalInstance.VMDriverConfigKey: "stubvmm"}}

	inst, _, err := instance.Create(nil, args, api.Project{Name: "default"}, false, nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if inst.Info().Name != "stubvmm" || third.creates != 1 || qemuStub.creates != 0 {
		t.Fatalf("create reached %q (stub creates=%d, qemu creates=%d)", inst.Info().Name, third.creates, qemuStub.creates)
	}

	inst, err = instance.Load(nil, args, api.Project{Name: "default"})
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if inst.Info().Name != "stubvmm" || third.loads != 1 || qemuStub.loads != 0 {
		t.Fatalf("load reached %q (stub loads=%d, qemu loads=%d)", inst.Info().Name, third.loads, qemuStub.loads)
	}

	statuses := DriverStatuses()
	if statuses["stubvmm"] == nil || !statuses["stubvmm"].Supported || statuses["stubvmm"].Info.Version != "1.0-stubvmm" {
		t.Fatalf("third driver status not reported by name: %+v", statuses["stubvmm"])
	}

	if statuses["qemu"] == nil || statuses["qemu"].Info.Version != "1.0-qemu" {
		t.Fatalf("qemu status replaced by the third driver: %+v", statuses["qemu"])
	}
}

// TestDriverRegistryOneMissing covers vmm-registry-one-missing: a failing secondary VM driver
// leaves the VM type operational and raises no instance type warning.
func TestDriverRegistryOneMissing(t *testing.T) {
	reason := errors.New("k7d socket /run/k7d/k7d.sock is absent")
	withDrivers(t,
		&stubDriver{name: "lxc", typ: instancetype.Container},
		&stubDriver{name: "qemu", typ: instancetype.VM},
		&stubDriver{name: "stubvmm", typ: instancetype.VM, err: reason},
	)

	statuses := DriverStatuses()
	missing := statuses["stubvmm"]
	if missing == nil || missing.Supported || !errors.Is(missing.Info.Error, reason) {
		t.Fatalf("failing driver not reported unavailable with its reason: %+v", missing)
	}

	for name, status := range statuses {
		if status.Warning != nil {
			t.Fatalf("driver %q raised an instance type warning: %+v", name, status.Warning)
		}
	}

	types := InstanceTypeStatuses()
	if types[instancetype.VM] != nil || types[instancetype.Container] != nil {
		t.Fatalf("instance types not operational: %v", types)
	}

	drivers := InstanceDriverStatuses()
	if drivers["qemu"] != nil || drivers["stubvmm"] == nil {
		t.Fatalf("per-driver availability wrong: %v", drivers)
	}

	name, err := DriverName(instancetype.VM, map[string]string{})
	if err != nil || name != "qemu" {
		t.Fatalf("QEMU VM resolves to %q, %v", name, err)
	}

	// With every VM driver failing, the VM type is not operational and a warning is raised.
	withDrivers(t,
		&stubDriver{name: "lxc", typ: instancetype.Container},
		&stubDriver{name: "qemu", typ: instancetype.VM, err: errors.New("no /dev/kvm")},
		&stubDriver{name: "stubvmm", typ: instancetype.VM, err: reason},
	)

	statuses = DriverStatuses()
	if statuses["qemu"].Warning == nil || statuses["stubvmm"].Warning == nil {
		t.Fatalf("no instance type warning with every VM driver failing")
	}

	if InstanceTypeStatuses()[instancetype.VM] == nil {
		t.Fatalf("VM type operational with every VM driver failing")
	}
}

// TestDriverRegistryDefault covers vmm-registry-default: a VM naming no driver selects qemu,
// containers select lxc, and the record gains no driver key.
func TestDriverRegistryDefault(t *testing.T) {
	qemuStub := &stubDriver{name: "qemu", typ: instancetype.VM}
	lxcStub := &stubDriver{name: "lxc", typ: instancetype.Container}
	withDrivers(t, lxcStub, qemuStub, &stubDriver{name: "stubvmm", typ: instancetype.VM})

	for _, config := range []map[string]string{nil, {}, {"limits.cpu": "2"}} {
		name, err := DriverName(instancetype.VM, config)
		if err != nil || name != "qemu" {
			t.Fatalf("VM with config %v resolves to %q, %v", config, name, err)
		}
	}

	name, err := DriverName(instancetype.Container, map[string]string{"volatile.container.oci": "true"})
	if err != nil || name != "lxc" {
		t.Fatalf("container resolves to %q, %v", name, err)
	}

	config := map[string]string{"limits.cpu": "2"}
	args := db.InstanceArgs{Name: "legacy", Type: instancetype.VM, Config: config}

	_, err = instance.Load(nil, args, api.Project{Name: "default"})
	if err != nil {
		t.Fatalf("load legacy VM: %v", err)
	}

	_, _, err = instance.Create(nil, args, api.Project{Name: "default"}, false, nil)
	if err != nil {
		t.Fatalf("create VM: %v", err)
	}

	if qemuStub.loads != 1 || qemuStub.creates != 1 {
		t.Fatalf("legacy VM did not reach qemu (loads=%d creates=%d)", qemuStub.loads, qemuStub.creates)
	}

	_, found := config[internalInstance.VMDriverConfigKey]
	if found || len(config) != 1 {
		t.Fatalf("driver key added to the stored record: %v", config)
	}

	_, err = instance.Load(nil, db.InstanceArgs{Name: "c1", Type: instancetype.Container}, api.Project{Name: "default"})
	if err != nil || lxcStub.loads != 1 {
		t.Fatalf("container did not reach lxc: %v", err)
	}
}

// TestDriverRegistryUnknown covers vmm-registry-unknown: an unregistered or incompatible driver
// is rejected by create and load with a named error, before any driver code runs.
func TestDriverRegistryUnknown(t *testing.T) {
	qemuStub := &stubDriver{name: "qemu", typ: instancetype.VM}
	lxcStub := &stubDriver{name: "lxc", typ: instancetype.Container}
	withDrivers(t, lxcStub, qemuStub)

	for driver, want := range map[string]string{"nosuchvmm": `Unknown instance driver "nosuchvmm"`, "lxc": `Instance driver "lxc" doesn't support instance type "virtual-machine"`} {
		args := db.InstanceArgs{Name: "v-" + driver, Type: instancetype.VM, Config: map[string]string{internalInstance.VMDriverConfigKey: driver}}

		_, _, err := instance.Create(nil, args, api.Project{Name: "default"}, false, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("create with driver %q: got %v, want %q", driver, err, want)
		}

		_, err = instance.Load(nil, args, api.Project{Name: "default"})
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), args.Name) {
			t.Fatalf("load with driver %q: got %v, want %q naming the instance", driver, err, want)
		}
	}

	// The create gate rejects the request before touching the database or storage (nil here).
	s := &state.State{InstanceTypes: InstanceTypeStatuses(), InstanceDrivers: InstanceDriverStatuses()}
	_, _, _, err := instance.CreateInternal(s, db.InstanceArgs{Name: "v3", Type: instancetype.VM, Config: map[string]string{internalInstance.VMDriverConfigKey: "nosuchvmm"}}, nil, false, false, false)
	if err == nil || !strings.Contains(err.Error(), "nosuchvmm") {
		t.Fatalf("create gate: got %v", err)
	}

	// Other instances keep loading.
	_, err = instance.Load(nil, db.InstanceArgs{Name: "ok", Type: instancetype.VM}, api.Project{Name: "default"})
	if err != nil || qemuStub.loads != 1 || qemuStub.creates != 0 {
		t.Fatalf("valid instance after an unknown one: %v (loads=%d creates=%d)", err, qemuStub.loads, qemuStub.creates)
	}
}

// TestDriverRegistryDefaultMissing covers vmm-registry-default-missing: with QEMU unavailable and
// another VM driver operational, a VM that names no driver fails naming qemu, with no fallback.
func TestDriverRegistryDefaultMissing(t *testing.T) {
	qemuStub := &stubDriver{name: "qemu", typ: instancetype.VM, err: errors.New("KVM support is missing (no /dev/kvm)")}
	other := &stubDriver{name: "stubvmm", typ: instancetype.VM}
	withDrivers(t, &stubDriver{name: "lxc", typ: instancetype.Container}, qemuStub, other)

	if InstanceTypeStatuses()[instancetype.VM] != nil {
		t.Fatalf("VM type not operational with one operational VM driver")
	}

	s := &state.State{InstanceTypes: InstanceTypeStatuses(), InstanceDrivers: InstanceDriverStatuses()}

	// A nil database makes any step past the gate panic, proving nothing is allocated.
	_, _, _, err := instance.CreateInternal(s, db.InstanceArgs{Name: "v1", Type: instancetype.VM, Config: map[string]string{}}, nil, false, false, false)
	if err == nil || !strings.Contains(err.Error(), `"qemu"`) {
		t.Fatalf("create naming no driver: got %v, want an error naming qemu", err)
	}

	if qemuStub.creates != 0 || other.creates != 0 {
		t.Fatalf("a driver was reached (qemu=%d other=%d)", qemuStub.creates, other.creates)
	}
}
