package main

import (
	"testing"

	"github.com/lxc/incus/v7/shared/api"
)

// listRow builds an instance row as incus list receives it from the server.
func listRow(name string, instType api.InstanceType, config map[string]string, ephemeral bool) instanceWithRemote {
	return instanceWithRemote{InstanceFull: api.InstanceFull{Instance: api.Instance{
		InstancePut: api.InstancePut{
			Config:    config,
			Ephemeral: ephemeral,
		},
		Name:           name,
		Type:           string(instType),
		ExpandedConfig: config,
		Status:         "Stopped",
	}}}
}

// TESTMASTER: id=list-vmm-k7d tier=fast parallel=yes
// TESTMASTER: id=list-vmm-qemu tier=fast parallel=yes
// TESTMASTER: id=list-vmm-container tier=fast parallel=yes
func TestListVMMColumnData(t *testing.T) {
	c := cmdList{}
	cases := []struct {
		name string
		row  instanceWithRemote
		vmm  string
		typ  string
	}{
		{"k7d vm", listRow("v1", api.InstanceTypeVM, map[string]string{"vm.driver": "k7d"}, false), "k7d", "VIRTUAL-MACHINE"},
		{"implicit qemu vm", listRow("v2", api.InstanceTypeVM, map[string]string{}, false), "qemu", "VIRTUAL-MACHINE"},
		{"explicit qemu vm", listRow("v3", api.InstanceTypeVM, map[string]string{"vm.driver": "qemu"}, false), "qemu", "VIRTUAL-MACHINE"},
		{"nil config vm", listRow("v4", api.InstanceTypeVM, nil, false), "qemu", "VIRTUAL-MACHINE"},
		{"ephemeral k7d vm", listRow("v5", api.InstanceTypeVM, map[string]string{"vm.driver": "k7d"}, true), "k7d", "VIRTUAL-MACHINE (EPHEMERAL)"},
		{"container", listRow("c1", api.InstanceTypeContainer, map[string]string{}, false), "", "CONTAINER"},
		{"app container", listRow("c2", api.InstanceTypeContainer, map[string]string{"volatile.container.oci": "true"}, false), "", "CONTAINER (APP)"},
		{"ephemeral container", listRow("c3", api.InstanceTypeContainer, nil, true), "", "CONTAINER (EPHEMERAL)"},
	}

	for _, tc := range cases {
		got := c.vmmColumnData(tc.row)
		if got != tc.vmm {
			t.Errorf("%s: VMM = %q, want %q", tc.name, got, tc.vmm)
		}

		got = c.typeColumnData(tc.row)
		if got != tc.typ {
			t.Errorf("%s: TYPE = %q, want %q", tc.name, got, tc.typ)
		}
	}

	// The expanded config wins over the local config.
	row := listRow("v6", api.InstanceTypeVM, map[string]string{}, false)
	row.ExpandedConfig = map[string]string{"vm.driver": "k7d"}
	got := c.vmmColumnData(row)
	if got != "k7d" {
		t.Errorf("expanded config: VMM = %q, want k7d", got)
	}
}

// layout parses `incus list` columns the way a run does, without a server:
// pre-run checks, then the project and location toggles.
func layout(t *testing.T, args []string, allProjects bool, clustered bool) (string, []string) {
	t.Helper()

	global := &cmdGlobal{}
	c := cmdList{global: global, lister: &listable[instanceWithRemote]{global: global}}
	cmd := c.command()

	err := cmd.ParseFlags(args)
	if err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}

	err = cmd.PreRunE(cmd, nil)
	if err != nil {
		t.Fatalf("pre-run %v: %v", args, err)
	}

	err = c.lister.toggle(projectToggle, allProjects)
	if err != nil {
		t.Fatalf("project toggle %v: %v", args, err)
	}

	err = c.lister.toggle(locationToggle, clustered)
	if err != nil {
		t.Fatalf("location toggle %v: %v", args, err)
	}

	header, _, err := c.lister.buildTableData(nil)
	if err != nil {
		t.Fatalf("header %v: %v", args, err)
	}

	return c.lister.activeRunes, header
}

// TESTMASTER: id=list-vmm-columns tier=fast parallel=yes
func TestListVMMLayout(t *testing.T) {
	cases := []struct {
		args        []string
		allProjects bool
		clustered   bool
		runes       string
	}{
		{nil, false, false, "ns46tvS"},
		{nil, false, true, "ns46tvSL"},
		{nil, true, true, "ens46tvSL"},
		{[]string{"-f", "compact"}, false, false, "ns46tvS"},
		{[]string{"-f", "markdown"}, false, true, "ns46tvSL"},
		{[]string{"-c", "ntv"}, false, true, "ntv"},
		{[]string{"-c", "ntv"}, true, true, "ntv"},
		{[]string{"-c", "n,v,user.comment"}, false, false, "nv"},
	}

	for _, tc := range cases {
		runes, _ := layout(t, tc.args, tc.allProjects, tc.clustered)
		if runes != tc.runes {
			t.Errorf("%v (all-projects=%v clustered=%v): columns %q, want %q", tc.args, tc.allProjects, tc.clustered, runes, tc.runes)
		}
	}

	_, header := layout(t, nil, false, true)
	want := []string{"NAME", "STATE", "IPV4", "IPV6", "TYPE", "VMM", "SNAPSHOTS", "LOCATION"}
	if len(header) != len(want) {
		t.Fatalf("header %v, want %v", header, want)
	}

	for i := range want {
		if header[i] != want[i] {
			t.Errorf("header %v, want %v", header, want)
			break
		}
	}
}

// TESTMASTER: id=list-vmm-compat tier=fast parallel=yes
func TestListVMMCompat(t *testing.T) {
	cases := []struct {
		args        []string
		allProjects bool
		clustered   bool
		runes       string
	}{
		{[]string{"-f", "csv"}, false, false, "ns46tS"},
		{[]string{"-f", "csv"}, false, true, "ns46tSL"},
		{[]string{"-f", "csv,noheader"}, true, true, "ens46tSL"},
		{[]string{"-f", "csv", "-c", "t"}, false, true, "t"},
		{[]string{"-f", "csv", "-c", "ntv"}, false, true, "ntv"},
		{[]string{"--fast"}, false, false, "nsacPt"},
		{[]string{"--fast", "-f", "csv"}, false, true, "nsacPtL"},
		{[]string{"-c", "ns46tS"}, false, false, "ns46tS"},
		{[]string{"-f", "json"}, false, false, "ns46tvS"},
	}

	for _, tc := range cases {
		runes, _ := layout(t, tc.args, tc.allProjects, tc.clustered)
		if runes != tc.runes {
			t.Errorf("%v (all-projects=%v clustered=%v): columns %q, want %q", tc.args, tc.allProjects, tc.clustered, runes, tc.runes)
		}
	}

	// Column L on a standalone server stays an error, explicit or with v.
	for _, cols := range []string{"ns46tSL", "ntvL"} {
		global := &cmdGlobal{}
		c := cmdList{global: global, lister: &listable[instanceWithRemote]{global: global}}
		cmd := c.command()

		err := cmd.ParseFlags([]string{"-c", cols})
		if err != nil {
			t.Fatal(err)
		}

		err = cmd.PreRunE(cmd, nil)
		if err != nil {
			t.Fatal(err)
		}

		err = c.lister.toggle(locationToggle, false)
		if err == nil {
			t.Errorf("-c %s on a standalone server: want the column L error, got nil", cols)
		}
	}
}
