package k7d

import "errors"

// ErrNoSuchTree identifies a tree the daemon does not own.
var ErrNoSuchTree = errors.New("No such k7d tree")

// TreeNode identifies a native checkpoint and its descendants.
type TreeNode struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Children []string `json:"children"`
}

// AdoptGroup prepares newly booted VMs as a coordinated native checkpoint.
func (c *Client) AdoptGroup(tree string, vms []string, memoryBytes uint64) (string, []uint64, error) {
	r, err := c.call(map[string]any{
		"op": "tree_adopt_cluster", "tree_id": tree, "vm_ids": vms,
		"budget": map[string]any{"max_live_vms": 2 * len(vms), "max_live_ram_bytes": 2 * memoryBytes, "max_disk_bytes": uint64(32) << 30, "max_chain_depth": 1},
	}, "tree_created")
	if err != nil {
		return "", nil, err
	}
	return r.RootID, r.GuestCIDs, nil
}

// ForkGroup captures the running members at one checkpoint.
func (c *Client) ForkGroup(tree, source, label string) (string, []uint64, error) {
	r, err := c.call(map[string]any{"op": "tree_fork", "tree_id": tree, "source_id": source, "label": label}, "tree_forked")
	if err != nil {
		return "", nil, err
	}
	return r.NodeID, r.GuestCIDs, nil
}

// GroupNodes returns registered nodes and the CIDs of their live members in network index order.
func (c *Client) GroupNodes(tree string) ([]TreeNode, map[string][]uint64, error) {
	r, err := c.call(map[string]any{"op": "tree_nodes", "tree_id": tree}, "tree_node_list")
	if err != nil {
		return nil, nil, err
	}
	return r.Nodes, r.LiveGuestCIDs, nil
}

// SetGroupProtection controls eviction of a managed node.
func (c *Client) SetGroupProtection(tree, node string, protected bool) error {
	action := "tree_unprotect"
	if protected {
		action = "tree_protect"
	}
	_, err := c.call(map[string]any{"op": action, "tree_id": tree, "node_id": node}, "ok")
	return err
}

// PruneGroup removes a node and its resources.
func (c *Client) PruneGroup(tree, node string) error {
	_, err := c.call(map[string]any{"op": "tree_prune", "tree_id": tree, "node_id": node}, "ok")
	return err
}

// DropGroup releases a tree after its root has been pruned.
func (c *Client) DropGroup(tree string) error {
	_, err := c.call(map[string]any{"op": "tree_drop", "tree_id": tree}, "ok")
	return err
}
