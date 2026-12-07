package main

import (
	"net/http"
	"slices"
	"strings"

	internalInstance "github.com/lxc/incus/v6/internal/instance"
	"github.com/lxc/incus/v6/internal/server/cluster"
	"github.com/lxc/incus/v6/internal/server/db"
	instanceDrivers "github.com/lxc/incus/v6/internal/server/instance/drivers"
	"github.com/lxc/incus/v6/internal/server/instance/instancetype"
	"github.com/lxc/incus/v6/internal/server/state"
	"github.com/lxc/incus/v6/shared/api"
	"github.com/lxc/incus/v6/shared/logger"
)

// Each cluster member advertises the instance drivers it has operational in its server
// environment (GET /1.0 environment.driver, probed at daemon start). Instances that name a
// driver explicitly (vm.driver) are placed only on members advertising it. Instances using their
// type's default driver keep the default placement, which assumes every member has it.

// instanceRequiredDriver returns the VM driver an instance names explicitly. It returns an empty
// string when the instance uses its type's default driver, and when it names a driver this server
// doesn't know, which instance validation then refuses.
func instanceRequiredDriver(config map[string]string) string {
	if config[internalInstance.VMDriverConfigKey] == "" {
		return ""
	}

	name, err := instanceDrivers.DriverName(instancetype.VM, config)
	if err != nil {
		return ""
	}

	return name
}

// memberInstanceDrivers returns the instance drivers a cluster member advertises as operational.
func memberInstanceDrivers(s *state.State, member db.NodeInfo) ([]string, error) {
	if member.Name == s.ServerName || member.Address == "" || member.Address == "0.0.0.0" {
		names := []string{}
		for name, err := range instanceDrivers.InstanceDriverStatuses() {
			if err == nil {
				names = append(names, name)
			}
		}

		return names, nil
	}

	client, err := cluster.Connect(member.Address, s.Endpoints.NetworkCert(), s.ServerCert(), nil, true)
	if err != nil {
		return nil, err
	}

	server, _, err := client.GetServer()
	if err != nil {
		return nil, err
	}

	names := []string{}
	for _, name := range strings.Split(server.Environment.Driver, "|") {
		name = strings.TrimSpace(name)
		if name != "" {
			names = append(names, name)
		}
	}

	return names, nil
}

// memberCheckInstanceDriver returns an error when a cluster member doesn't advertise the driver
// as operational. An empty driver name always passes.
func memberCheckInstanceDriver(s *state.State, member db.NodeInfo, driver string) error {
	if driver == "" {
		return nil
	}

	names, err := memberInstanceDrivers(s, member)
	if err != nil {
		return api.StatusErrorf(http.StatusServiceUnavailable, "Failed getting the instance drivers of cluster member %q: %v", member.Name, err)
	}

	if !slices.Contains(names, driver) {
		return api.StatusErrorf(http.StatusBadRequest, "Cluster member %q has no operational %q instance driver (it advertises %q)", member.Name, driver, strings.Join(names, ", "))
	}

	return nil
}

// filterMembersByInstanceDriver returns the members that advertise the driver as operational.
// An empty driver name keeps every member.
func filterMembersByInstanceDriver(s *state.State, members []db.NodeInfo, driver string) []db.NodeInfo {
	if driver == "" {
		return members
	}

	capable := make([]db.NodeInfo, 0, len(members))
	for _, member := range members {
		err := memberCheckInstanceDriver(s, member, driver)
		if err != nil {
			logger.Debug("Skipping cluster member for instance placement", logger.Ctx{"member": member.Name, "driver": driver, "err": err})
			continue
		}

		capable = append(capable, member)
	}

	return capable
}

// errNoCapableMember is returned when no candidate member advertises the instance's driver.
func errNoCapableMember(driver string) error {
	return api.StatusErrorf(http.StatusBadRequest, "No eligible cluster member has an operational %q instance driver", driver)
}
