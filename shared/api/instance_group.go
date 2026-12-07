package api

// InstanceGroupPost requests a group operation in the current project.
//
// swagger:model
//
// API extension: instance_group_fork.
type InstanceGroupPost struct {
	// Operation to perform (prepare, fork or delete).
	Action string `json:"action" yaml:"action"`

	// Name of the group to prepare, create as a fork, or delete.
	Name string `json:"name" yaml:"name"`

	// Existing stopped VMs in network index order, for prepare.
	Members []string `json:"members,omitempty" yaml:"members,omitempty"`

	// Prepared source group, for fork.
	Source string `json:"source,omitempty" yaml:"source,omitempty"`

	// New instance names in the same order as the source members, for fork.
	Children []string `json:"children,omitempty" yaml:"children,omitempty"`
}
