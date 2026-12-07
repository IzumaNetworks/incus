package k7d

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDaemon answers each request on a unix socket with reply(request) and records the requests.
func fakeDaemon(t *testing.T, reply func(req map[string]any) map[string]any) (*Client, *[]map[string]any) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "k7d.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = listener.Close() })

	requests := &[]map[string]any{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			line, err := bufio.NewReader(conn).ReadBytes('\n')
			if err == nil {
				req := map[string]any{}
				_ = json.Unmarshal(line, &req)
				*requests = append(*requests, req)

				resp, _ := json.Marshal(reply(req))
				_, _ = conn.Write(append(resp, '\n'))
			}

			_ = conn.Close()
		}
	}()

	return NewClient(path), requests
}

func TestForkVMSendsSandboxID(t *testing.T) {
	client, requests := fakeDaemon(t, func(req map[string]any) map[string]any {
		return map[string]any{"status": "vm_forked", "vm_id": "vm-2", "guest_cid": 12, "source_guest_cid": 11}
	})

	forked, err := client.ForkVM("vm-1", "iabc_default")
	if err != nil {
		t.Fatal(err)
	}

	if forked.VMID != "vm-2" || forked.GuestCID != 12 || forked.SourceGuestCID != 11 {
		t.Fatalf("unexpected fork result %+v", forked)
	}

	req := (*requests)[0]
	if req["op"] != "fork_vm" || req["vm_id"] != "vm-1" || req["sandbox_id"] != "iabc_default" {
		t.Fatalf("unexpected fork request %v", req)
	}
}

func TestForkVMOmitsEmptySandboxID(t *testing.T) {
	client, requests := fakeDaemon(t, func(req map[string]any) map[string]any {
		return map[string]any{"status": "vm_forked", "vm_id": "vm-2", "guest_cid": 12}
	})

	_, err := client.ForkVM("vm-1", "")
	if err != nil {
		t.Fatal(err)
	}

	_, ok := (*requests)[0]["sandbox_id"]
	if ok {
		t.Fatalf("request carries an empty sandbox_id: %v", (*requests)[0])
	}
}

func TestNoSuchVM(t *testing.T) {
	client, _ := fakeDaemon(t, func(req map[string]any) map[string]any {
		return map[string]any{"status": "error", "message": "no such VM: vm-9"}
	})

	_, err := client.VMStatus("vm-9")
	if !errors.Is(err, ErrNoSuchVM) {
		t.Fatalf("want ErrNoSuchVM, got %v", err)
	}

	err = client.StopVM("vm-9")
	if !errors.Is(err, ErrNoSuchVM) {
		t.Fatalf("want ErrNoSuchVM from StopVM, got %v", err)
	}
}

func TestDaemonError(t *testing.T) {
	client, _ := fakeDaemon(t, func(req map[string]any) map[string]any {
		return map[string]any{"status": "error", "message": "fork_warm(vm-1): out of memory"}
	})

	_, err := client.ForkVM("vm-1", "")
	if err == nil || errors.Is(err, ErrNoSuchVM) || !strings.Contains(err.Error(), "out of memory") {
		t.Fatalf("want the daemon's message, got %v", err)
	}
}

func TestUnexpectedStatus(t *testing.T) {
	client, _ := fakeDaemon(t, func(req map[string]any) map[string]any {
		return map[string]any{"status": "pong", "version": "0.10.0"}
	})

	_, err := client.ForkVM("vm-1", "")
	if err == nil || !strings.Contains(err.Error(), "Unexpected k7d") {
		t.Fatalf("want an unexpected status error, got %v", err)
	}
}

func TestDaemonNotRunning(t *testing.T) {
	client := NewClient(filepath.Join(t.TempDir(), "missing.sock"))

	_, err := client.Ping()
	if err == nil || !strings.Contains(err.Error(), "k7d isn't running") {
		t.Fatalf("want a not running error, got %v", err)
	}
}
