package drivers

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lxc/incus/v7/internal/linux"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/termios"
)

// k7d emulates the guest's serial port as output only: the kernel console lands in a buffer that
// dump_serial returns, and k7d offers no call that writes to the guest's serial input. The k7d
// driver therefore serves the interactive console from a getty that incus-agent runs on a guest
// terminal, bridged to a host terminal pair whose controller side the console handler reads and
// writes. Window size changes on that terminal reach the guest terminal. The buffered serial
// output stays available through ConsoleLog.

// k7dConsoleCommand is the guest program behind the interactive console: a getty on the terminal
// the agent allocates, as a serial getty would run on a serial port.
var k7dConsoleCommand = []string{"/sbin/agetty", "--noclear", "--8bits", "--local-line", "-", "vt220"}

// k7dConsoleSession is one attached interactive console.
type k7dConsoleSession struct {
	cmd  *qemuCmd
	done chan struct{}
}

// k7dConsoles holds the attached console of each instance. A new attach ends the earlier session,
// as a serial console has one user at a time.
var k7dConsoles = struct {
	sync.Mutex
	sessions map[string]*k7dConsoleSession
}{sessions: map[string]*k7dConsoleSession{}}

// Console returns the controller side of a terminal attached to a guest getty. Closing the
// returned channel ends the guest session.
func (d *k7d) Console(protocol string) (*os.File, chan struct{}, error) {
	switch protocol {
	case instance.ConsoleTypeVGA:
		return nil, nil, d.CheckCapability(instance.CapabilityConsoleVGA)
	case instance.ConsoleTypeConsole:
	default:
		return nil, nil, fmt.Errorf("Unknown protocol %q", protocol)
	}

	if !d.IsRunning() || d.IsFrozen() {
		return nil, nil, errors.New("Instance is not running")
	}

	key := project.Instance(d.project.Name, d.name)
	k7dConsoleEnd(key)

	ptx, pty, err := linux.OpenPty(0, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed allocating a console terminal: %w", err)
	}

	// The bridge side passes bytes unchanged and must not block on close, so it runs raw and
	// non-blocking through the runtime poller.
	_, err = termios.MakeRaw(int(pty.Fd()))
	if err != nil {
		_ = ptx.Close()
		_ = pty.Close()
		return nil, nil, fmt.Errorf("Failed configuring the console terminal: %w", err)
	}

	bridgeFd, err := unix.Dup(int(pty.Fd()))
	_ = pty.Close()
	if err != nil {
		_ = ptx.Close()
		return nil, nil, err
	}

	err = unix.SetNonblock(bridgeFd, true)
	if err != nil {
		_ = unix.Close(bridgeFd)
		_ = ptx.Close()
		return nil, nil, err
	}

	bridge := os.NewFile(uintptr(bridgeFd), "k7d-console")

	req := api.InstanceExecPost{
		Command:     k7dConsoleCommand,
		Interactive: true,
		Width:       80,
		Height:      25,
		Environment: map[string]string{"TERM": "vt220"},
	}

	cmd, err := d.agentExec(req, bridge, bridge, bridge)
	if err != nil {
		_ = bridge.Close()
		_ = ptx.Close()
		return nil, nil, fmt.Errorf("Failed starting the guest console: %w", err)
	}

	session := &k7dConsoleSession{cmd: cmd, done: make(chan struct{})}
	k7dConsoles.Lock()
	k7dConsoles.sessions[key] = session
	k7dConsoles.Unlock()

	chDisconnect := make(chan struct{}, 1)
	go d.consoleRun(key, session, bridge, chDisconnect)

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceConsole.Event(d, logger.Ctx{"type": protocol}))

	return ptx, chDisconnect, nil
}

// consoleRun forwards window size changes to the guest terminal and ends the guest session when
// the console disconnects, or the console when the guest session ends.
func (d *k7d) consoleRun(key string, session *k7dConsoleSession, bridge *os.File, chDisconnect chan struct{}) {
	exited := make(chan struct{})
	go func() {
		_, _ = session.cmd.Wait()
		close(exited)
	}()

	rc, err := bridge.SyscallConn()
	if err != nil {
		d.logger.Warn("Failed accessing the console terminal", logger.Ctx{"err": err})
	}

	var width, height uint16
	ticker := time.NewTicker(200 * time.Millisecond)

loop:
	for {
		select {
		case <-exited:
			break loop
		case <-chDisconnect:
			// Hang up the getty and its login session, as a serial line drop would.
			_ = session.cmd.Signal(unix.SIGHUP)
			select {
			case <-exited:
			case <-time.After(3 * time.Second):
				_ = session.cmd.Signal(unix.SIGKILL)
				select {
				case <-exited:
				case <-time.After(2 * time.Second):
				}
			}

			break loop
		case <-ticker.C:
			if rc == nil {
				continue
			}

			var ws *unix.Winsize
			_ = rc.Control(func(fd uintptr) {
				ws, _ = unix.IoctlGetWinsize(int(fd), unix.TIOCGWINSZ)
			})

			if ws == nil || ws.Col == 0 || ws.Row == 0 || (ws.Col == width && ws.Row == height) {
				continue
			}

			err := session.cmd.WindowResize(0, int(ws.Col), int(ws.Row))
			if err == nil {
				width, height = ws.Col, ws.Row
			}
		}
	}

	ticker.Stop()

	// Closing the bridge side makes reads of the controller side fail, which ends the handler.
	_ = bridge.Close()

	k7dConsoles.Lock()
	if k7dConsoles.sessions[key] == session {
		delete(k7dConsoles.sessions, key)
	}

	k7dConsoles.Unlock()
	close(session.done)
}

// k7dConsoleEnd hangs up the attached console of an instance, if any, and waits for it to end.
func k7dConsoleEnd(key string) {
	k7dConsoles.Lock()
	session := k7dConsoles.sessions[key]
	k7dConsoles.Unlock()

	if session == nil {
		return
	}

	_ = session.cmd.Signal(unix.SIGHUP)
	select {
	case <-session.done:
	case <-time.After(3 * time.Second):
		_ = session.cmd.Signal(unix.SIGKILL)
		select {
		case <-session.done:
		case <-time.After(2 * time.Second):
		}
	}
}
