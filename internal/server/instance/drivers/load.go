package drivers

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	internalInstance "github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/db/warningtype"
	"github.com/lxc/incus/v7/internal/server/device"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/validate"
)

// instanceDriver describes one instance driver.
type instanceDriver struct {
	// instanceType is the instance type the driver serves.
	instanceType instancetype.Type

	// new returns an empty driver value, used to probe Info().
	new func() instance.Instance

	// load and create build an instance of this driver from its database record.
	load   func(s *state.State, args db.InstanceArgs, p api.Project) (instance.Instance, error)
	create func(s *state.State, args db.InstanceArgs, p api.Project, partialDeviceValidation bool, op *operations.Operation) (instance.Instance, revert.Hook, error)

	// vsock is true when the driver's guests reach the daemon through the vsock listener.
	vsock bool
}

// Instance driver definitions, keyed by driver name.
// Several drivers can serve one instance type. A further driver adds one entry here and one driver file.
var instanceDrivers = map[string]instanceDriver{
	"lxc": {
		instanceType: instancetype.Container,
		new:          func() instance.Instance { return &lxc{} },
		load:         lxcLoad,
		create:       lxcCreate,
	},
	"qemu": {
		instanceType: instancetype.VM,
		new:          func() instance.Instance { return &qemu{} },
		load:         qemuLoad,
		create:       qemuCreate,
		vsock:        true,
	},
	"k7d": {
		instanceType: instancetype.VM,
		new:          func() instance.Instance { return &k7d{} },
		load:         k7dLoad,
		create:       k7dCreate,
		vsock:        true,
	},
}

// defaultDrivers maps each instance type to the driver used when the instance names none.
var defaultDrivers = map[instancetype.Type]string{
	instancetype.Container: "lxc",
	instancetype.VM:        "qemu",
}

// DriverStatus definition.
type DriverStatus struct {
	Info      instance.Info
	Warning   *cluster.Warning
	Supported bool
}

// Supported instance drivers cache variables.
var (
	driverStatusesMu sync.Mutex
	driverStatuses   map[string]*DriverStatus
)

// Temporary instance reference storage (for hooks).
var (
	instanceRefsMu sync.Mutex
	instanceRefs   map[string]instance.Instance
)

func init() {
	// Expose load to the instance package, to avoid circular imports.
	instance.Load = load

	// Expose validDevices to the instance package, to avoid circular imports.
	instance.ValidDevices = validDevices

	// Expose create to the instance package, to avoid circular imports.
	instance.Create = create

	// Expose the driver selection to the instance package, to avoid circular imports.
	instance.DriverName = DriverName
}

// DriverName returns the name of the driver serving an instance of the given type and local config.
// A VM selects its driver with the vm.driver config key and an absent key selects the type's default driver.
func DriverName(instanceType instancetype.Type, config map[string]string) (string, error) {
	name := defaultDrivers[instanceType]
	if instanceType == instancetype.VM && config[internalInstance.VMDriverConfigKey] != "" {
		name = config[internalInstance.VMDriverConfigKey]
	}

	if name == "" {
		return "", fmt.Errorf("Invalid instance type %q", instanceType)
	}

	driver, ok := instanceDrivers[name]
	if !ok {
		return "", fmt.Errorf("Unknown instance driver %q", name)
	}

	if driver.instanceType != instanceType {
		return "", fmt.Errorf("Instance driver %q doesn't support instance type %q", name, instanceType)
	}

	return name, nil
}

// load creates the underlying instance type struct and returns it as an Instance.
func load(s *state.State, args db.InstanceArgs, p api.Project) (instance.Instance, error) {
	name, err := DriverName(args.Type, args.Config)
	if err != nil {
		return nil, fmt.Errorf("Failed loading instance %q: %w", args.Name, err)
	}

	return instanceDrivers[name].load(s, args, p)
}

// validDevices validate instance device configs.
func validDevices(s *state.State, p api.Project, instanceType instancetype.Type, localDevices deviceConfig.Devices, expandedDevices deviceConfig.Devices) error {
	instConf := &common{
		dbType:          instanceType,
		localDevices:    localDevices.Clone(),
		expandedDevices: expandedDevices.Clone(),
		project:         p,
	}

	var checkedDevices []string

	checkDevices := func(devices deviceConfig.Devices, expanded bool) error {
		// Check each device individually using the device package.
		for deviceName, devConf := range devices {
			if expanded && slices.Contains(checkedDevices, deviceName) {
				continue // Don't check the device twice if present in both local and expanded.
			}

			// Validate the device name.
			err := validate.IsDeviceName(deviceName)
			if err != nil {
				return fmt.Errorf("Invalid device name %q: %w", deviceName, err)
			}

			err = device.Validate(instConf, s, deviceName, devConf, false)
			if err != nil {
				if expanded && errors.Is(err, device.ErrUnsupportedDevType) {
					// Skip unsupported devices in expanded config.
					// This allows mixed instance type profiles to be used where some devices
					// are only supported with specific instance types.
					continue
				}

				return fmt.Errorf("Device validation failed for %q: %w", deviceName, err)
			}

			checkedDevices = append(checkedDevices, deviceName)
		}

		return nil
	}

	// Check each local device individually using the device package.
	// Use the cloned config from instConf.localDevices so that the driver cannot modify it.
	err := checkDevices(instConf.localDevices, false)
	if err != nil {
		return err
	}

	if len(expandedDevices) > 0 {
		// Check we have a root disk if in expanded validation mode.
		_, _, err := internalInstance.GetRootDiskDevice(expandedDevices.CloneNative())
		if err != nil {
			return fmt.Errorf("Failed detecting root disk device: %w", err)
		}

		// Check each expanded device individually using the device package.
		// Use the cloned config from instConf.expandedDevices so that the driver cannot modify it.
		err = checkDevices(instConf.expandedDevices, true)
		if err != nil {
			return err
		}
	}

	// Reject device names that would take over the volatile keys of another device.
	names := []string{}
	for _, devices := range []deviceConfig.Devices{localDevices, expandedDevices} {
		for name := range devices {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}

	for _, name := range names {
		for _, other := range names {
			if internalInstance.DeviceVolatileKeyConflict(name, other) {
				return fmt.Errorf("Device name %q conflicts with the volatile keys of device %q", name, other)
			}
		}
	}

	return nil
}

func create(s *state.State, args db.InstanceArgs, p api.Project, partialDeviceValidation bool, op *operations.Operation) (instance.Instance, revert.Hook, error) {
	name, err := DriverName(args.Type, args.Config)
	if err != nil {
		return nil, nil, err
	}

	return instanceDrivers[name].create(s, args, p, partialDeviceValidation, op)
}

// DriverStatuses returns a map of DriverStatus structs for all instance drivers, keyed by driver name.
// The first time this function is called each of the instance drivers will be probed for support and the result
// will be cached internally to make subsequent calls faster.
// An instance type is operational when any of its drivers is. A failing driver only raises an instance type
// warning when no driver of its type is operational.
func DriverStatuses() map[string]*DriverStatus {
	driverStatusesMu.Lock()
	defer driverStatusesMu.Unlock()

	if driverStatuses != nil {
		return driverStatuses
	}

	driverStatuses = make(map[string]*DriverStatus, len(instanceDrivers))
	operationalTypes := map[instancetype.Type]bool{}

	for name, instanceDriver := range instanceDrivers {
		driverStatus := &DriverStatus{}

		driverInfo := instanceDriver.new().Info()
		driverStatus.Info = driverInfo
		driverStatus.Supported = true

		if driverInfo.Error != nil || driverInfo.Version == "" {
			driverStatus.Supported = false
		} else {
			operationalTypes[instanceDriver.instanceType] = true
		}

		driverStatuses[name] = driverStatus
	}

	for name, driverStatus := range driverStatuses {
		driverInfo := driverStatus.Info

		if driverStatus.Supported {
			logger.Info("Instance driver operational", logger.Ctx{"type": driverInfo.Type, "driver": name})
			continue
		}

		if operationalTypes[instanceDrivers[name].instanceType] {
			logger.Warn("Instance driver not operational", logger.Ctx{"type": driverInfo.Type, "driver": name, "err": driverInfo.Error})
			continue
		}

		logger.Warn("Instance type not operational", logger.Ctx{"type": driverInfo.Type, "driver": name, "err": driverInfo.Error})

		driverStatus.Warning = &cluster.Warning{
			TypeCode:    warningtype.InstanceTypeNotOperational,
			LastMessage: fmt.Sprintf("%v", driverInfo.Error),
		}
	}

	return driverStatuses
}

// DriverNames returns the names of all registered instance drivers, sorted.
func DriverNames() []string {
	names := make([]string, 0, len(instanceDrivers))
	for name := range instanceDrivers {
		names = append(names, name)
	}

	slices.Sort(names)

	return names
}

// DriverType returns the instance type a registered driver serves.
func DriverType(name string) (instancetype.Type, bool) {
	driver, ok := instanceDrivers[name]
	if !ok {
		return instancetype.Any, false
	}

	return driver.instanceType, true
}

// InstanceTypeStatuses returns, for each instance type, nil when at least one of its drivers is operational,
// otherwise the error of the type's default driver.
func InstanceTypeStatuses() map[instancetype.Type]error {
	drivers := DriverStatuses()

	types := make(map[instancetype.Type]error, len(defaultDrivers))
	for instanceType, defaultName := range defaultDrivers {
		status, ok := drivers[defaultName]
		if !ok {
			continue
		}

		types[instanceType] = status.Info.Error
		if types[instanceType] == nil && !status.Supported {
			types[instanceType] = fmt.Errorf("Instance driver %q isn't operational", defaultName)
		}
	}

	for name, status := range drivers {
		if status.Supported {
			types[instanceDrivers[name].instanceType] = nil
		}
	}

	return types
}

// InstanceDriverStatuses returns, for each driver name, nil when the driver is operational, otherwise its error.
func InstanceDriverStatuses() map[string]error {
	drivers := DriverStatuses()

	statuses := make(map[string]error, len(drivers))
	for name, status := range drivers {
		statuses[name] = status.Info.Error
		if statuses[name] == nil && !status.Supported {
			statuses[name] = fmt.Errorf("Instance driver %q isn't operational", name)
		}
	}

	return statuses
}

// VsockSupported returns true when an operational driver uses the vsock listener.
func VsockSupported() bool {
	for name, status := range DriverStatuses() {
		if status.Supported && instanceDrivers[name].vsock {
			return true
		}
	}

	return false
}

// instanceRefGet retrieves an instance reference.
func instanceRefGet(projectName string, instName string) instance.Instance {
	instanceRefsMu.Lock()
	defer instanceRefsMu.Unlock()

	return instanceRefs[project.Instance(projectName, instName)]
}

// instanceRefSet stores a reference to an instance.
func instanceRefSet(inst instance.Instance) {
	instanceRefsMu.Lock()
	defer instanceRefsMu.Unlock()

	if instanceRefs == nil {
		instanceRefs = make(map[string]instance.Instance)
	}

	instanceRefs[project.Instance(inst.Project().Name, inst.Name())] = inst
}

// instanceRefClear removes an instance reference.
func instanceRefClear(inst instance.Instance) {
	instanceRefsMu.Lock()
	defer instanceRefsMu.Unlock()

	delete(instanceRefs, project.Instance(inst.Project().Name, inst.Name()))
}
