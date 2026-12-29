// Package launcher keeps a worker's daemon running and swaps its versions.
//
// workfarm-launcher lives at a fixed path, is started at logon and starts
// the daemon from the install folder. It contains no workfarm protocol: it
// speaks only a small JSON-lines control channel on loopback with the daemon
// it started, and with a newer launcher that takes over from it. When the
// daemon asks for a swap, the launcher stops it, puts the new version in
// place, health-checks it and, if the check fails, restores the previous
// version and marks the new one bad. It holds the machine awake through
// every restart, so a swap never lets the worker fall asleep.
package launcher

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/release"
)

// Environment the launcher gives the daemon.
const (
	EnvAddr    = "WORKFARM_LAUNCHER"       // control address, 127.0.0.1:port
	EnvToken   = "WORKFARM_LAUNCHER_TOKEN" // proves the caller was started by it
	EnvInstall = "WORKFARM_INSTALL_DIR"
)

// HealthTimeout is how long a new daemon has to open its listener, read its
// state and answer the launcher.
const HealthTimeout = 30 * time.Second

// Layout is where an install keeps its programs and state.
type Layout struct {
	Install string // %LOCALAPPDATA%\Programs\workfarm
	Data    string // %LOCALAPPDATA%\workfarm
	GOOS    string
}

// Daemon is the path the daemon always runs from. Firewall rules name it, so
// it never moves: a swap copies the new version over it.
func (l Layout) Daemon() string {
	return filepath.Join(l.Install, release.Binary(release.KindDaemon, l.GOOS))
}

// Launcher is the launcher's own fixed path.
func (l Layout) Launcher() string {
	return filepath.Join(l.Install, release.Binary(release.KindLauncher, l.GOOS))
}

// Version is where a version of kind is kept on disk.
func (l Layout) Version(kind, v string) string {
	dir := v
	if kind == release.KindLauncher {
		dir = "launcher-" + v
	}
	return filepath.Join(l.Install, "versions", dir, release.Binary(kind, l.GOOS))
}

func (l Layout) dir() string         { return filepath.Join(l.Data, "launcher") }
func (l Layout) StateFile() string   { return filepath.Join(l.dir(), "state.json") }
func (l Layout) lockFile() string    { return filepath.Join(l.dir(), "launcher.lock") }
func (l Layout) controlFile() string { return filepath.Join(l.dir(), "control.json") }

// DaemonLog is where the daemon's output goes.
func (l Layout) DaemonLog() string { return filepath.Join(l.Data, "daemon.log") }

// LauncherLog is where the launcher logs.
func (l Layout) LauncherLog() string { return filepath.Join(l.Data, "launcher.log") }

// State is what the launcher records about versions. Only the launcher
// writes it; the daemon reads it.
type State struct {
	Active   string            `json:"active"`
	Previous string            `json:"previous,omitempty"`
	Launcher string            `json:"launcher,omitempty"`
	Bad      map[string]string `json:"bad,omitempty"` // "daemon 0.4.0" -> why
	Failure  *Failure          `json:"failure,omitempty"`
}

// Failure is the last update that did not take.
type Failure struct {
	Kind    string    `json:"kind"`
	Version string    `json:"version"`
	Reason  string    `json:"reason"`
	At      time.Time `json:"at"`
}

// BadKey names a version in State.Bad.
func BadKey(kind, v string) string { return kind + " " + v }

// ReadState reads the launcher's state; a missing file is an empty state.
func ReadState(l Layout) State {
	var s State
	fsutil.ReadJSON(l.StateFile(), &s)
	return s
}

// ---- control channel -------------------------------------------------------

// Msg is one line on the control channel.
type Msg struct {
	Op      string `json:"op"`
	Token   string `json:"token,omitempty"`
	Version string `json:"version,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Port    int    `json:"port,omitempty"`
	PID     int    `json:"pid,omitempty"`
	// For a swap: a version to mark bad on the way (a rollback marks the
	// version it leaves), and why.
	MarkBad   string `json:"mark_bad,omitempty"`
	BadReason string `json:"bad_reason,omitempty"`
	OK        bool   `json:"ok,omitempty"`
	Error     string `json:"error,omitempty"`
	Launcher  string `json:"launcher,omitempty"` // launcher version, in replies
}

// Ops.
const (
	OpHello    = "hello"    // daemon -> launcher, first
	OpReady    = "ready"    // daemon -> launcher, listener open and state read
	OpSwap     = "swap"     // daemon -> launcher: install this staged version
	OpStop     = "stop"     // launcher -> daemon: finish running jobs and exit
	OpTakeover = "takeover" // new launcher -> old launcher
)

type conn struct {
	c   net.Conn
	r   *bufio.Scanner
	wmu sync.Mutex
}

func newConn(c net.Conn) *conn {
	s := bufio.NewScanner(c)
	s.Buffer(make([]byte, 64<<10), 64<<10)
	return &conn{c: c, r: s}
}

func (c *conn) send(m Msg) error {
	b, _ := json.Marshal(m)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := c.c.Write(append(b, '\n'))
	return err
}

func (c *conn) recv() (Msg, error) {
	var m Msg
	if !c.r.Scan() {
		if err := c.r.Err(); err != nil {
			return m, err
		}
		return m, errors.New("control channel closed")
	}
	return m, json.Unmarshal(c.r.Bytes(), &m)
}

type controlInfo struct {
	Addr    string `json:"addr"`
	Token   string `json:"token"`
	PID     int    `json:"pid"`
	Version string `json:"version"`
}

func newToken() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- daemon side -----------------------------------------------------------

// Client is the daemon's end of the control channel.
type Client struct {
	c        *conn
	Launcher string // the launcher's version
	Install  string
	stop     chan struct{}
	stopOnce sync.Once
	replies  chan Msg
}

// FromEnv connects to the launcher that started this process, if one did.
func FromEnv(daemonVersion string) (*Client, error) {
	addr, token := os.Getenv(EnvAddr), os.Getenv(EnvToken)
	if addr == "" {
		return nil, nil
	}
	nc, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("launcher at %s: %w", addr, err)
	}
	c := newConn(nc)
	if err := c.send(Msg{Op: OpHello, Token: token, Version: daemonVersion, PID: os.Getpid()}); err != nil {
		nc.Close()
		return nil, err
	}
	nc.SetReadDeadline(time.Now().Add(10 * time.Second))
	reply, err := c.recv()
	nc.SetReadDeadline(time.Time{})
	if err != nil || !reply.OK {
		nc.Close()
		return nil, fmt.Errorf("launcher refused the daemon: %v%s", err, reply.Error)
	}
	cl := &Client{c: c, Launcher: reply.Launcher, Install: os.Getenv(EnvInstall), stop: make(chan struct{}), replies: make(chan Msg, 1)}
	go cl.read()
	return cl, nil
}

func (cl *Client) read() {
	for {
		m, err := cl.c.recv()
		if err != nil {
			// The launcher is gone; the daemon carries on without it.
			return
		}
		switch m.Op {
		case OpStop:
			cl.stopOnce.Do(func() { close(cl.stop) })
		default:
			select {
			case cl.replies <- m:
			default:
			}
		}
	}
}

// Stop is closed when the launcher asks the daemon to finish and exit.
func (cl *Client) Stop() <-chan struct{} { return cl.stop }

// Ready tells the launcher the daemon is serving on port.
func (cl *Client) Ready(port int) error { return cl.c.send(Msg{Op: OpReady, Port: port}) }

// Swap asks the launcher to install a staged version. On success the
// daemon must exit promptly (for a daemon release; a launcher release
// replaces the launcher, which then stops this daemon).
func (cl *Client) Swap(kind, v, markBad, badReason string) error {
	if err := cl.c.send(Msg{Op: OpSwap, Kind: kind, Version: v, MarkBad: markBad, BadReason: badReason}); err != nil {
		return err
	}
	select {
	case m := <-cl.replies:
		if !m.OK {
			return errors.New(m.Error)
		}
		return nil
	case <-time.After(30 * time.Second):
		return errors.New("the launcher did not answer the swap request")
	}
}
