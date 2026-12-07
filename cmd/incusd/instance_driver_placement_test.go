package main

import (
	"testing"
)

func TestInstanceRequiredDriver(t *testing.T) {
	for config, want := range map[string]string{
		"":          "",
		"k7d":       "k7d",
		"qemu":      "qemu",
		"nosuchvmm": "",
		"lxc":       "",
	} {
		c := map[string]string{}
		if config != "" {
			c["vm.driver"] = config
		}

		got := instanceRequiredDriver(c)
		if got != want {
			t.Errorf("vm.driver=%q: got %q, want %q", config, got, want)
		}
	}
}

func TestFilterMembersWithoutDriver(t *testing.T) {
	// Instances using their type's default driver keep every candidate, without asking members.
	members := filterMembersByInstanceDriver(nil, nil, "")
	if members != nil {
		t.Fatalf("got %v", members)
	}

	err := errNoCapableMember("k7d")
	if err == nil || err.Error() != `No eligible cluster member has an operational "k7d" instance driver` {
		t.Fatalf("got %v", err)
	}
}
