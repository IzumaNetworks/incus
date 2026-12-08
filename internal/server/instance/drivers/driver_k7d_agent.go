package drivers

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/internal/ports"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	"github.com/lxc/incus/v7/internal/server/metrics"
	localvsock "github.com/lxc/incus/v7/internal/server/vsock"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/subprocess"
)

// The k7d driver runs Incus's own incus-agent in the guest. The agent's configuration (the same
// files the QEMU driver shares with its guests) reaches the guest on a read-only ext4 disk labelled
// incus-agent, which the agent loader mounts. The host reaches the agent over vsock on the guest
// context ID k7d assigned, recorded in volatile.vsock_id.

// buildAgentConfigDisk writes the agent configuration directory into a read-only ext4 image labelled
// incus-agent.
func buildAgentConfigDisk(configDir string, diskPath string) error {
	var size int64 = 16 * 1024 * 1024
	err := filepath.WalkDir(configDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}

		size += info.Size() + 4096

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed sizing agent configuration: %w", err)
	}

	size = (size + 1024*1024 - 1) / (1024 * 1024) * (1024 * 1024)

	tmpPath := diskPath + ".tmp"
	_ = os.Remove(tmpPath)

	err = os.WriteFile(tmpPath, nil, 0o600)
	if err != nil {
		return err
	}

	err = os.Truncate(tmpPath, size)
	if err != nil {
		return err
	}

	_, err = subprocess.RunCommand("mkfs.ext4", "-q", "-F", "-O", "^has_journal", "-L", "incus-agent", "-d", configDir, tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("Failed building agent configuration disk: %w", err)
	}

	return os.Rename(tmpPath, diskPath)
}

// runSetfacl runs setfacl with the given arguments.
func runSetfacl(args ...string) (string, error) {
	out, err := subprocess.RunCommand("setfacl", args...)
	if err != nil {
		return out, fmt.Errorf("setfacl %v: %w", args, err)
	}

	return out, nil
}

// fileOwnerUID returns the owner of a file.
func fileOwnerUID(info fs.FileInfo) (int, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return -1, false
	}

	return int(st.Uid), true
}

// agentCID returns the guest context ID of the current boot.
func (d *k7d) agentCID() (uint32, error) {
	cid, err := strconv.ParseUint(d.localConfig[k7dKeyCID], 10, 32)
	if err != nil || cid == 0 {
		return 0, errQemuAgentOffline
	}

	return uint32(cid), nil
}

// getAgentClient returns an HTTPS client for the guest agent, after checking that it listens.
func (d *k7d) getAgentClient() (*http.Client, error) {
	cid, err := d.agentCID()
	if err != nil {
		return nil, err
	}

	conn, err := localvsock.Dial(cid, uint32(ports.HTTPSDefaultPort))
	if err != nil {
		return nil, errQemuAgentOffline
	}

	_ = conn.Close()

	agentCert, _, clientCert, clientKey, err := d.qemuView().generateAgentCert()
	if err != nil {
		return nil, err
	}

	return localvsock.HTTPClient(cid, ports.HTTPSDefaultPort, clientCert, clientKey, agentCert)
}

// agentSync flushes the guest's file systems.
func (d *k7d) agentSync(timeout time.Duration) error {
	client, err := d.getAgentClient()
	if err != nil {
		return err
	}

	if timeout <= 0 || timeout > time.Minute {
		timeout = time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	client.Timeout = timeout
	agent, err := incus.ConnectIncusHTTPWithContext(ctx, nil, client)
	if err != nil {
		return err
	}
	defer agent.Disconnect()

	args := incus.InstanceExecArgs{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}
	op, err := agent.ExecInstance("", api.InstanceExecPost{Command: []string{"sync"}, WaitForWS: true}, &args)
	if err != nil {
		return err
	}
	if err = op.WaitContext(ctx); err != nil {
		return err
	}
	code, ok := op.Get().Metadata["return"].(float64)
	if !ok || code != 0 {
		return fmt.Errorf("Guest sync failed (exit status %v)", op.Get().Metadata["return"])
	}
	return nil
}

// agentGetState returns the instance state the guest agent reports.
func (d *k7d) agentGetState() (*api.InstanceState, error) {
	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	agent, err := incus.ConnectIncusHTTP(nil, client)
	if err != nil {
		return nil, fmt.Errorf("Failed connecting to agent: %w", err)
	}

	defer agent.Disconnect()

	status, _, err := agent.GetInstanceState("")
	if err != nil {
		return nil, err
	}

	return status, nil
}

// getAgentMetrics returns the metrics the guest agent reports.
func (d *k7d) getAgentMetrics() (*metrics.MetricSet, error) {
	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	agent, err := incus.ConnectIncusHTTP(&incus.ConnectionArgs{SkipGetEvents: true, SkipGetServer: true}, client)
	if err != nil {
		return nil, fmt.Errorf("Failed connecting to agent: %w", err)
	}

	defer agent.Disconnect()

	resp, _, err := agent.RawQuery("GET", "/1.0/metrics", nil, "")
	if err != nil {
		return nil, err
	}

	var m metrics.Metrics

	err = json.Unmarshal(resp.Metadata, &m)
	if err != nil {
		return nil, err
	}

	return metrics.MetricSetFromAPI(&m, map[string]string{"project": d.project.Name, "name": d.name, "type": instancetype.VM.String()})
}

// fileSFTPConn returns a connection to the agent SFTP endpoint.
func (d *k7d) fileSFTPConn() (net.Conn, error) {
	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	httpTransport, ok := client.Transport.(*http.Transport)
	if !ok {
		return nil, errors.New("Unexpected agent transport")
	}

	u, err := url.Parse("https://custom.socket/1.0/sftp")
	if err != nil {
		return nil, err
	}

	req := &http.Request{
		Method:     http.MethodGet,
		URL:        u,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     make(http.Header),
		Host:       u.Host,
	}

	req.Header["Upgrade"] = []string{"sftp"}
	req.Header["Connection"] = []string{"Upgrade"}

	conn, err := httpTransport.DialContext(context.Background(), "tcp", "8443")
	if err != nil {
		return nil, err
	}

	tlsConn := tls.Client(conn, httpTransport.TLSClientConfig)
	err = tlsConn.Handshake()
	if err != nil {
		return nil, err
	}

	err = req.Write(tlsConn)
	if err != nil {
		return nil, err
	}

	resp, err := http.ReadResponse(bufio.NewReader(tlsConn), req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, fmt.Errorf("Dialing failed: expected status code 101 got %d", resp.StatusCode)
	}

	if resp.Header.Get("Upgrade") != "sftp" {
		return nil, errors.New("Missing or unexpected Upgrade header in response")
	}

	return tlsConn, nil
}

// exec runs a command in the guest through the agent.
func (d *k7d) exec(req api.InstanceExecPost, stdin *os.File, stdout *os.File, stderr *os.File) (instance.Cmd, error) {
	cmd, err := d.agentExec(req, stdin, stdout, stderr)
	if err != nil {
		return nil, err
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceExec.Event(d, logger.Ctx{"command": req.Command}))

	return cmd, nil
}

// agentExec starts a command in the guest through the agent, streaming its standard input and
// output through the given reader and writers.
func (d *k7d) agentExec(req api.InstanceExecPost, stdin io.Reader, stdout io.Writer, stderr io.Writer) (*qemuCmd, error) {
	reverter := revert.New()
	defer reverter.Fail()

	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	agent, err := incus.ConnectIncusHTTP(nil, client)
	if err != nil {
		d.logger.Error("Failed to connect to the agent", logger.Ctx{"err": err})
		return nil, errors.New("Failed to connect to the agent")
	}

	reverter.Add(agent.Disconnect)

	dataDone := make(chan bool)
	controlSendCh := make(chan api.InstanceExecControl)
	controlResCh := make(chan error)

	controlHandler := func(control *websocket.Conn) {
		closeMsg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
		defer func() { _ = control.WriteMessage(websocket.CloseMessage, closeMsg) }()

		for {
			select {
			case cmd := <-controlSendCh:
				controlResCh <- control.WriteJSON(cmd)
			case <-dataDone:
				return
			}
		}
	}

	args := incus.InstanceExecArgs{
		Stdin:    stdin,
		Stdout:   stdout,
		Stderr:   stderr,
		DataDone: dataDone,
		Control:  controlHandler,
	}

	req.WaitForWS = true
	req.RecordOutput = false

	op, err := agent.ExecInstance("", req, &args)
	if err != nil {
		return nil, err
	}

	instCmd := &qemuCmd{
		cmd:              op,
		attachedChildPid: 0,
		dataDone:         args.DataDone,
		cleanupFunc:      reverter.Clone().Fail,
		controlSendCh:    controlSendCh,
		controlResCh:     controlResCh,
	}

	reverter.Success()

	return instCmd, nil
}
