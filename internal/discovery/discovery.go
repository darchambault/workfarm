// Package discovery announces workfarm daemons on the local network over
// mDNS/DNS-SD (_workfarm._tcp) and finds them from the controller.
//
// Discovery only says where a daemon is and what it has; it grants nothing.
// Every connection is still checked against the pinned certificate, so a
// forged announcement can at worst point the controller at an address whose
// TLS handshake then fails.
package discovery

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/libp2p/zeroconf/v2"
)

// Service is the DNS-SD service type.
const Service = "_workfarm._tcp"

const domain = "local."

// Record is what a daemon announces. Text keys are short: a TXT string
// holds at most 255 bytes.
type Record struct {
	ID         string // certificate fingerprint, lowercase hex
	Version    string
	ProtoMin   int
	ProtoMax   int
	OS         string
	Cores      int
	RAMGB      float64
	DiskFreeGB float64
	GPU        string   // first GPU, if any
	Queue      int      // workloads queued or running in workgate; -1 unknown
	Jobs       int      // workfarm jobs queued or running
	Unity      []string // editor versions
	Toolchains []string // msvc, windows-sdk
}

// Text encodes r as TXT strings.
func (r Record) Text() []string {
	gpu := r.GPU
	if len(gpu) > 200 {
		gpu = gpu[:200]
	}
	return []string{
		"id=" + r.ID,
		"v=" + r.Version,
		fmt.Sprintf("proto=%d-%d", r.ProtoMin, r.ProtoMax),
		"os=" + r.OS,
		"cores=" + strconv.Itoa(r.Cores),
		fmt.Sprintf("ram=%.1f", r.RAMGB),
		fmt.Sprintf("disk=%.0f", r.DiskFreeGB),
		"gpu=" + gpu,
		"queue=" + strconv.Itoa(r.Queue),
		"jobs=" + strconv.Itoa(r.Jobs),
		"unity=" + clip(strings.Join(r.Unity, ","), 240),
		"tc=" + strings.Join(r.Toolchains, ","),
	}
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func split(v string) []string {
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

// Parse decodes TXT strings; unknown keys are ignored.
func Parse(text []string) Record {
	r := Record{Queue: -1}
	for _, t := range text {
		k, v, _ := strings.Cut(t, "=")
		switch k {
		case "id":
			r.ID = strings.ToLower(v)
		case "v":
			r.Version = v
		case "proto":
			a, b, _ := strings.Cut(v, "-")
			r.ProtoMin, _ = strconv.Atoi(a)
			r.ProtoMax, _ = strconv.Atoi(b)
		case "os":
			r.OS = v
		case "cores":
			r.Cores, _ = strconv.Atoi(v)
		case "ram":
			r.RAMGB, _ = strconv.ParseFloat(v, 64)
		case "disk":
			r.DiskFreeGB, _ = strconv.ParseFloat(v, 64)
		case "gpu":
			r.GPU = v
		case "queue":
			r.Queue, _ = strconv.Atoi(v)
		case "jobs":
			r.Jobs, _ = strconv.Atoi(v)
		case "unity":
			r.Unity = split(v)
		case "tc":
			r.Toolchains = split(v)
		}
	}
	return r
}

// Announcer keeps a daemon's record on the network.
type Announcer struct{ srv *zeroconf.Server }

// Announce starts announcing instance (the machine's name) on port.
func Announce(instance string, port int, r Record) (*Announcer, error) {
	srv, err := zeroconf.Register(instance, Service, domain, port, r.Text(), nil)
	if err != nil {
		return nil, err
	}
	return &Announcer{srv: srv}, nil
}

// Update replaces the announced record.
func (a *Announcer) Update(r Record) { a.srv.SetText(r.Text()) }

// Close withdraws the announcement.
func (a *Announcer) Close() { a.srv.Shutdown() }

// Found is a daemon seen on the network.
type Found struct {
	Instance string
	Host     string // its mDNS host name
	Addrs    []net.IP
	Port     int
	Record   Record
}

// Address is the first address to dial, preferring IPv4.
func (f Found) Address() string {
	if len(f.Addrs) == 0 {
		return net.JoinHostPort(strings.TrimSuffix(f.Host, "."), strconv.Itoa(f.Port))
	}
	return net.JoinHostPort(f.Addrs[0].String(), strconv.Itoa(f.Port))
}

// Browse listens for daemons for wait and returns those it heard, one per
// daemon id.
func Browse(ctx context.Context, wait time.Duration) ([]Found, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	entries := make(chan *zeroconf.ServiceEntry, 32)
	byID := map[string]Found{}
	browsed := make(chan error, 1)
	go func() { browsed <- zeroconf.Browse(ctx, Service, domain, entries) }()
	var err error
collect:
	for {
		select {
		case e, ok := <-entries:
			if !ok {
				break collect
			}
			r := Parse(e.Text)
			if r.ID == "" {
				continue
			}
			addrs := append(append([]net.IP{}, e.AddrIPv4...), e.AddrIPv6...)
			byID[r.ID] = Found{Instance: e.Instance, Host: e.HostName, Addrs: addrs, Port: e.Port, Record: r}
		case err = <-browsed:
			// Browse ends with the context; entries it queued are read
			// above until the channel closes, or gone if it never opened.
			if err != nil && ctx.Err() == nil {
				return nil, err
			}
			browsed = nil
			if ctx.Err() == nil {
				break collect
			}
		case <-ctx.Done():
			if browsed == nil {
				break collect
			}
			select {
			case err = <-browsed:
				browsed = nil
			case <-time.After(time.Second):
				break collect
			}
		}
	}
	out := make([]Found, 0, len(byID))
	for _, f := range byID {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Instance < out[j].Instance })
	return out, nil
}
