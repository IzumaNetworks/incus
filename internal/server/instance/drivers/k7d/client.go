// Package k7d is a client for the control socket of the k7d microVM daemon.
//
// The protocol is newline-delimited JSON over a Unix socket: each request is
// one JSON object tagged by "op", and each response is one JSON object tagged
// by "status". A response with status "error" carries a "message".
package k7d

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

// DefaultSocketPath is the path of the k7d control socket.
const DefaultSocketPath = "/run/k7d/k7d.sock"

// ErrNoSuchVM is returned when k7d has no VM with the requested identifier.
var ErrNoSuchVM = errors.New("No such k7d VM")

// Client talks to one k7d daemon.
type Client struct {
	// SocketPath is the k7d control socket.
	SocketPath string

	// Timeout bounds each request, from connect to the response line.
	Timeout time.Duration
}

// NewClient returns a client for the k7d control socket at path.
func NewClient(path string) *Client {
	if path == "" {
		path = DefaultSocketPath
	}

	return &Client{SocketPath: path, Timeout: 2 * time.Minute}
}

// ShareConfig is a virtiofs share.
type ShareConfig struct {
	HostDir    string `json:"host_dir"`
	GuestMount string `json:"guest_mount"`
	ReadOnly   bool   `json:"readonly,omitempty"`
}

// BlockDeviceConfig is a raw virtio-blk disk image, attached in order as /dev/vda, /dev/vdb, ...
type BlockDeviceConfig struct {
	HostPath string `json:"host_path"`
	ReadOnly bool   `json:"readonly,omitempty"`
}

// NetConfig attaches the VM to the bridge named after ClusterID.
type NetConfig struct {
	ClusterID string  `json:"cluster_id"`
	VMIndex   *uint32 `json:"vm_index,omitempty"`
}

// VMConfig holds the create_vm parameters.
type VMConfig struct {
	Kernel       string              `json:"kernel,omitempty"`
	Initrd       string              `json:"initrd,omitempty"`
	Cmdline      string              `json:"cmdline,omitempty"`
	MemoryMB     uint64              `json:"memory_mb"`
	VCPUs        uint32              `json:"vcpus"`
	CPUQuota     *uint64             `json:"cpu_quota,omitempty"`
	CPUPeriod    *uint64             `json:"cpu_period,omitempty"`
	Vsock        bool                `json:"vsock"`
	Virtiofs     []ShareConfig       `json:"virtiofs,omitempty"`
	BlockDevices []BlockDeviceConfig `json:"block_devices,omitempty"`
	SandboxID    string              `json:"sandbox_id,omitempty"`
	Network      *NetConfig          `json:"network,omitempty"`
}

// VM describes one VM known to k7d.
type VM struct {
	VMID      string `json:"vm_id"`
	GuestCID  uint64 `json:"guest_cid"`
	State     string `json:"state"`
	SandboxID string `json:"sandbox_id"`
	VMIndex   *int   `json:"vm_index"`
	Pooled    bool   `json:"pooled"`
	Kernel    string `json:"kernel"`
}

// Forked describes the child created by fork_vm.
type Forked struct {
	VMID           string `json:"vm_id"`
	GuestCID       uint64 `json:"guest_cid"`
	SourceGuestCID uint64 `json:"source_guest_cid"`
}

// response is the union of the response fields this client reads.
type response struct {
	Status  string          `json:"status"`
	Message string          `json:"message"`
	Version string          `json:"version"`
	Console string          `json:"console"`
	VMs     json.RawMessage `json:"vms"`

	RootID        string              `json:"root_id"`
	NodeID        string              `json:"node_id"`
	GuestCIDs     []uint64            `json:"guest_cids"`
	Nodes         []TreeNode          `json:"nodes"`
	LiveGuestCIDs map[string][]uint64 `json:"live_guest_cids"`

	VM
	SourceGuestCID uint64 `json:"source_guest_cid"`
}

// call sends one request and decodes its response. A daemon error becomes a Go error.
func (c *Client) call(req map[string]any, want string) (*response, error) {
	conn, err := net.DialTimeout("unix", c.SocketPath, 5*time.Second)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("k7d isn't running (no listener on %q): %w", c.SocketPath, err)
		}

		return nil, fmt.Errorf("Failed connecting to k7d at %q: %w", c.SocketPath, err)
	}

	defer func() { _ = conn.Close() }()

	if c.Timeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(c.Timeout))
	}

	line, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	_, err = conn.Write(append(line, '\n'))
	if err != nil {
		return nil, fmt.Errorf("Failed sending k7d %q request: %w", req["op"], err)
	}

	reader := bufio.NewReaderSize(conn, 1024*1024)
	respLine, err := reader.ReadBytes('\n')
	if err != nil && len(respLine) == 0 {
		return nil, fmt.Errorf("Failed reading k7d %q response: %w", req["op"], err)
	}

	resp := &response{}
	err = json.Unmarshal(respLine, resp)
	if err != nil {
		return nil, fmt.Errorf("Failed parsing k7d %q response: %w", req["op"], err)
	}

	if resp.Status == "error" {
		if strings.HasPrefix(resp.Message, "no such tree:") {
			return nil, fmt.Errorf("%w: %s", ErrNoSuchTree, resp.Message)
		}

		if strings.HasPrefix(resp.Message, "no such VM") {
			return nil, fmt.Errorf("%w: %s", ErrNoSuchVM, resp.Message)
		}

		return nil, fmt.Errorf("k7d %s: %s", req["op"], resp.Message)
	}

	if want != "" && resp.Status != want {
		return nil, fmt.Errorf("Unexpected k7d %q response status %q", req["op"], resp.Status)
	}

	return resp, nil
}

// Ping returns the k7d daemon version.
func (c *Client) Ping() (string, error) {
	resp, err := c.call(map[string]any{"op": "ping"}, "pong")
	if err != nil {
		return "", err
	}

	return resp.Version, nil
}

// CreateVM creates and boots a VM.
func (c *Client) CreateVM(config VMConfig) (*VM, error) {
	resp, err := c.call(map[string]any{"op": "create_vm", "config": config}, "vm_created")
	if err != nil {
		return nil, err
	}

	vm := resp.VM
	vm.State = "running"

	return &vm, nil
}

// VMStatus returns the state of a VM.
func (c *Client) VMStatus(vmID string) (*VM, error) {
	resp, err := c.call(map[string]any{"op": "vm_status", "vm_id": vmID}, "vm_state")
	if err != nil {
		return nil, err
	}

	vm := resp.VM

	return &vm, nil
}

// ListVMs returns every VM k7d owns.
func (c *Client) ListVMs() ([]VM, error) {
	resp, err := c.call(map[string]any{"op": "list_vms"}, "vm_list")
	if err != nil {
		return nil, err
	}

	vms := []VM{}
	if len(resp.VMs) > 0 {
		err = json.Unmarshal(resp.VMs, &vms)
		if err != nil {
			return nil, fmt.Errorf("Failed parsing k7d VM list: %w", err)
		}
	}

	return vms, nil
}

// StopVM shuts a VM down; k7d forgets it.
func (c *Client) StopVM(vmID string) error {
	_, err := c.call(map[string]any{"op": "stop_vm", "vm_id": vmID}, "ok")
	return err
}

// PauseVM stops a VM's vCPUs, keeping its memory and devices.
func (c *Client) PauseVM(vmID string) error {
	_, err := c.call(map[string]any{"op": "pause_vm", "vm_id": vmID}, "ok")
	return err
}

// ResumeVM restarts a paused VM's vCPUs.
func (c *Client) ResumeVM(vmID string) error {
	_, err := c.call(map[string]any{"op": "resume_vm", "vm_id": vmID}, "ok")
	return err
}

// DumpSerial returns the serial console output buffered for a VM.
func (c *Client) DumpSerial(vmID string) (string, error) {
	resp, err := c.call(map[string]any{"op": "dump_serial", "vm_id": vmID}, "serial_dump")
	if err != nil {
		return "", err
	}

	return resp.Console, nil
}

// ForkVM live-forks a running VM into a new running VM. A non-empty sandboxID registers the
// child under that identity, and k7d names the child's private bridge after it.
func (c *Client) ForkVM(vmID string, sandboxID string) (*Forked, error) {
	req := map[string]any{"op": "fork_vm", "vm_id": vmID}
	if sandboxID != "" {
		req["sandbox_id"] = sandboxID
	}

	resp, err := c.call(req, "vm_forked")
	if err != nil {
		return nil, err
	}

	return &Forked{VMID: resp.VMID, GuestCID: resp.GuestCID, SourceGuestCID: resp.SourceGuestCID}, nil
}
