package main

import (
	"testing"

	"github.com/lxc/incus/v7/shared/api"
)

func TestValidateInstanceGroupPost(t *testing.T) {
	tests := []struct {
		name  string
		req   api.InstanceGroupPost
		valid bool
	}{
		{"prepare", api.InstanceGroupPost{Action: "prepare", Name: "group", Members: []string{"vm1", "vm2"}}, true},
		{"fork", api.InstanceGroupPost{Action: "fork", Name: "child", Source: "group", Children: []string{"child1", "child2"}}, true},
		{"delete", api.InstanceGroupPost{Action: "delete", Name: "group"}, true},
		{"unknown action", api.InstanceGroupPost{Action: "move", Name: "group"}, false},
		{"empty group name", api.InstanceGroupPost{Action: "delete"}, false},
		{"invalid group name", api.InstanceGroupPost{Action: "delete", Name: "bad/name"}, false},
		{"empty prepare", api.InstanceGroupPost{Action: "prepare", Name: "group"}, false},
		{"duplicate prepare member", api.InstanceGroupPost{Action: "prepare", Name: "group", Members: []string{"vm1", "vm1"}}, false},
		{"snapshot member", api.InstanceGroupPost{Action: "prepare", Name: "group", Members: []string{"vm1/snap"}}, false},
		{"prepare with source", api.InstanceGroupPost{Action: "prepare", Name: "group", Source: "old", Members: []string{"vm1"}}, false},
		{"fork with empty source", api.InstanceGroupPost{Action: "fork", Name: "child", Children: []string{"child1"}}, false},
		{"fork onto source", api.InstanceGroupPost{Action: "fork", Name: "group", Source: "group", Children: []string{"child1"}}, false},
		{"empty fork", api.InstanceGroupPost{Action: "fork", Name: "child", Source: "group"}, false},
		{"duplicate child name", api.InstanceGroupPost{Action: "fork", Name: "child", Source: "group", Children: []string{"vm1", "vm1"}}, false},
		{"fork with members", api.InstanceGroupPost{Action: "fork", Name: "child", Source: "group", Members: []string{"src1"}, Children: []string{"vm1"}}, false},
		{"delete with members", api.InstanceGroupPost{Action: "delete", Name: "group", Members: []string{"vm1"}}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateInstanceGroupPost(tt.req)
			if (err == nil) != tt.valid {
				t.Fatalf("validateInstanceGroupPost() returned %v, want valid=%v", err, tt.valid)
			}
		})
	}
}
