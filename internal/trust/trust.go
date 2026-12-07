// Package trust keeps the pins each side holds: the controllers a daemon has
// approved, the pairing requests waiting on the worker, and the hosts a
// controller has paired with.
//
// The daemon and the worker-side CLI (pending, approve) are separate
// processes, so everything lives in small files written atomically; the
// daemon re-reads them on each connection.
package trust

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/darchambault/workfarm/internal/fsutil"
)

// ---- daemon side -----------------------------------------------------------

// Controller is a controller the worker approved.
type Controller struct {
	Fingerprint string    `json:"fingerprint"`
	HostName    string    `json:"host_name"`
	PairedAt    time.Time `json:"paired_at"`
}

// PendingState is where a pairing request stands.
type PendingState string

const (
	Pending  PendingState = "pending"
	Rejected PendingState = "rejected"
)

// Request is a pairing request waiting for a person at the worker.
type Request struct {
	Fingerprint string       `json:"fingerprint"`
	HostName    string       `json:"host_name"`
	Code        string       `json:"code"`
	RequestedAt time.Time    `json:"requested_at"`
	State       PendingState `json:"state"`
}

// Daemon is the daemon's trust folder.
type Daemon struct{ Dir string }

func (d Daemon) controllersPath() string { return filepath.Join(d.Dir, "controllers.json") }
func (d Daemon) pendingDir() string      { return filepath.Join(d.Dir, "pending") }
func (d Daemon) windowPath() string      { return filepath.Join(d.Dir, "pairing-open") }

// Controllers lists the approved controllers.
func (d Daemon) Controllers() ([]Controller, error) {
	var cs []Controller
	if err := fsutil.ReadJSON(d.controllersPath(), &cs); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return cs, nil
}

// IsPinned reports whether fp belongs to an approved controller.
func (d Daemon) IsPinned(fp string) bool {
	cs, err := d.Controllers()
	if err != nil {
		return false
	}
	for _, c := range cs {
		if strings.EqualFold(c.Fingerprint, fp) {
			return true
		}
	}
	return false
}

// Controller returns the approved controller with fingerprint fp.
func (d Daemon) Controller(fp string) (Controller, bool) {
	cs, _ := d.Controllers()
	for _, c := range cs {
		if strings.EqualFold(c.Fingerprint, fp) {
			return c, true
		}
	}
	return Controller{}, false
}

// WindowOpen reports whether unknown controllers may reach Pairing: while
// no controller is paired yet, or until the time `workfarm pending --open`
// recorded.
func (d Daemon) WindowOpen() bool {
	if cs, err := d.Controllers(); err == nil && len(cs) == 0 {
		return true
	}
	data, err := os.ReadFile(d.windowPath())
	if err != nil {
		return false
	}
	until, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	return err == nil && time.Now().Before(until)
}

// OpenWindow lets unknown controllers request pairing for the given time.
func (d Daemon) OpenWindow(dur time.Duration) (time.Time, error) {
	until := time.Now().Add(dur).Truncate(time.Second)
	return until, fsutil.WriteAtomic(d.windowPath(), []byte(until.Format(time.RFC3339)+"\n"), 0o644)
}

// AddRequest records or refreshes a pairing request. A rejected request
// stays rejected.
func (d Daemon) AddRequest(r Request) (Request, error) {
	path := filepath.Join(d.pendingDir(), strings.ToLower(r.Fingerprint)+".json")
	var old Request
	if err := fsutil.ReadJSON(path, &old); err == nil && old.State == Rejected {
		return old, nil
	}
	r.State = Pending
	return r, fsutil.WriteJSON(path, r)
}

// Request returns the pairing request from fp, if one exists.
func (d Daemon) Request(fp string) (Request, bool) {
	var r Request
	err := fsutil.ReadJSON(filepath.Join(d.pendingDir(), strings.ToLower(fp)+".json"), &r)
	return r, err == nil
}

// Requests lists the requests still waiting, oldest first.
func (d Daemon) Requests() ([]Request, error) {
	entries, err := os.ReadDir(d.pendingDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var rs []Request
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var r Request
		if fsutil.ReadJSON(filepath.Join(d.pendingDir(), e.Name()), &r) == nil && r.State == Pending {
			rs = append(rs, r)
		}
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].RequestedAt.Before(rs[j].RequestedAt) })
	return rs, nil
}

func (d Daemon) findByCode(code string) (Request, error) {
	rs, err := d.Requests()
	if err != nil {
		return Request{}, err
	}
	for _, r := range rs {
		if r.Code == code {
			return r, nil
		}
	}
	return Request{}, fmt.Errorf("no pending pairing request with code %s", code)
}

// Approve pins the controller whose request shows code.
func (d Daemon) Approve(code string) (Controller, error) {
	r, err := d.findByCode(code)
	if err != nil {
		return Controller{}, err
	}
	cs, err := d.Controllers()
	if err != nil {
		return Controller{}, err
	}
	c := Controller{Fingerprint: strings.ToLower(r.Fingerprint), HostName: r.HostName, PairedAt: time.Now().UTC()}
	kept := cs[:0]
	for _, old := range cs {
		if !strings.EqualFold(old.Fingerprint, c.Fingerprint) {
			kept = append(kept, old)
		}
	}
	if err := fsutil.WriteJSON(d.controllersPath(), append(kept, c)); err != nil {
		return Controller{}, err
	}
	os.Remove(filepath.Join(d.pendingDir(), strings.ToLower(r.Fingerprint)+".json"))
	return c, nil
}

// Reject refuses the request showing code; that controller's later requests
// stay refused until the file under pending/ is deleted.
func (d Daemon) Reject(code string) error {
	r, err := d.findByCode(code)
	if err != nil {
		return err
	}
	r.State = Rejected
	return fsutil.WriteJSON(filepath.Join(d.pendingDir(), strings.ToLower(r.Fingerprint)+".json"), r)
}

// Unpair deletes the pin of the controller whose fingerprint starts with
// prefix (at least 8 characters).
func (d Daemon) Unpair(prefix string) (Controller, error) {
	cs, err := d.Controllers()
	if err != nil {
		return Controller{}, err
	}
	i, err := matchPrefix(len(cs), func(i int) string { return cs[i].Fingerprint }, prefix)
	if err != nil {
		return Controller{}, err
	}
	c := cs[i]
	cs = append(cs[:i], cs[i+1:]...)
	if cs == nil {
		cs = []Controller{}
	}
	return c, fsutil.WriteJSON(d.controllersPath(), cs)
}

func matchPrefix(n int, fp func(int) string, prefix string) (int, error) {
	prefix = strings.ToLower(prefix)
	if len(prefix) < 8 {
		return -1, fmt.Errorf("give at least 8 characters of the id")
	}
	found := -1
	for i := 0; i < n; i++ {
		if strings.HasPrefix(strings.ToLower(fp(i)), prefix) {
			if found >= 0 {
				return -1, fmt.Errorf("id %s is ambiguous", prefix)
			}
			found = i
		}
	}
	if found < 0 {
		return -1, fmt.Errorf("no paired peer with id %s", prefix)
	}
	return found, nil
}

// ---- controller side -------------------------------------------------------

// Host is a worker the controller paired with. The hosts file is also the
// manual host list.
type Host struct {
	Name        string    `toml:"name"`
	Address     string    `toml:"address"`
	Fingerprint string    `toml:"fingerprint"`
	PairedAt    time.Time `toml:"paired_at"`
}

type hostsFile struct {
	Host []Host `toml:"host"`
}

// Hosts is the controller's hosts file.
type Hosts struct{ Path string }

// List returns the paired hosts.
func (h Hosts) List() ([]Host, error) {
	var f hostsFile
	if _, err := toml.DecodeFile(h.Path, &f); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: %w", h.Path, err)
	}
	return f.Host, nil
}

// Find returns the host named name, or the only host when name is empty.
func (h Hosts) Find(name string) (Host, error) {
	hs, err := h.List()
	if err != nil {
		return Host{}, err
	}
	if len(hs) == 0 {
		return Host{}, fmt.Errorf("no paired hosts; run `workfarm pair <address>` first")
	}
	if name == "" {
		if len(hs) == 1 {
			return hs[0], nil
		}
		return Host{}, fmt.Errorf("several hosts are paired; choose one with --host")
	}
	for _, x := range hs {
		if strings.EqualFold(x.Name, name) {
			return x, nil
		}
	}
	return Host{}, fmt.Errorf("no paired host named %q", name)
}

// Put adds or replaces the host with the same name.
func (h Hosts) Put(x Host) error {
	hs, err := h.List()
	if err != nil {
		return err
	}
	kept := hs[:0]
	for _, old := range hs {
		if !strings.EqualFold(old.Name, x.Name) {
			kept = append(kept, old)
		}
	}
	return h.write(append(kept, x))
}

// Remove deletes the host named name.
func (h Hosts) Remove(name string) (Host, error) {
	hs, err := h.List()
	if err != nil {
		return Host{}, err
	}
	for i, x := range hs {
		if strings.EqualFold(x.Name, name) {
			return x, h.write(append(hs[:i], hs[i+1:]...))
		}
	}
	return Host{}, fmt.Errorf("no paired host named %q", name)
}

func (h Hosts) write(hs []Host) error {
	var b strings.Builder
	b.WriteString("# workfarm: workers this controller has paired with (the manual host list).\n")
	b.WriteString("# `workfarm pair` and `workfarm unpair` maintain this file.\n\n")
	if err := toml.NewEncoder(&b).Encode(hostsFile{Host: hs}); err != nil {
		return err
	}
	return fsutil.WriteAtomic(h.Path, []byte(b.String()), 0o600)
}
