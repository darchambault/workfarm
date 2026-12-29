// Package controller is the side you run on your own machine: it pairs with
// workers, snapshots a project, sends what the worker lacks, submits the
// job, streams its output and brings results back.
package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/darchambault/workfarm/internal/identity"
	"github.com/darchambault/workfarm/internal/store"
	"github.com/darchambault/workfarm/internal/transport"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/version"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// Controller holds the controller's identity and folders.
type Controller struct {
	Home     string // home.Controller(root)
	ID       *identity.Identity
	Hosts    trust.Hosts
	Store    store.Store
	HostName string
	// Err receives workfarm's own messages; job output goes to Out.
	Err io.Writer
	Out io.Writer
	// NoDiscovery keeps the controller off mDNS: no browsing for moved
	// hosts or unpaired workers.
	NoDiscovery bool
	// NoUpdates keeps the controller from offering its releases to workers.
	NoUpdates bool
	// LocalWorkgate is this machine's workgate, for --host local and for
	// --host auto to weigh this machine too; empty disables both.
	LocalWorkgate string
}

// New loads (or creates) the controller identity under dir.
func New(dir string) (*Controller, error) {
	host, _ := os.Hostname()
	id, err := identity.LoadOrCreate(dir, "controller", "workfarm controller "+host)
	if err != nil {
		return nil, err
	}
	return &Controller{
		Home:     dir,
		ID:       id,
		Hosts:    trust.Hosts{Path: filepath.Join(dir, "hosts.toml")},
		Store:    store.Store{Dir: filepath.Join(dir, "store")},
		HostName: host,
		Err:      os.Stderr,
		Out:      os.Stdout,
	}, nil
}

func (c *Controller) say(format string, args ...any) {
	fmt.Fprintf(c.Err, "[workfarm] "+format+"\n", args...)
}

// Conn is a connection to a paired worker that has completed Hello.
type Conn struct {
	Host  trust.Host
	Hello *wfpb.HelloResponse
	cc    *grpc.ClientConn
	Store wfpb.StoreClient
	Jobs  wfpb.JobsClient
}

// Close closes the connection.
func (k *Conn) Close() error { return k.cc.Close() }

// TransportError marks a failure to reach or keep talking to the worker.
type TransportError struct{ Err error }

func (e *TransportError) Error() string { return e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

func isTransport(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return true
	}
	return false
}

// Connect dials a paired host and checks that both speak a common protocol.
// If the saved address does not answer, it looks for the host on the
// network and, when its pinned certificate answers at a new address, saves
// that address.
func (c *Controller) Connect(ctx context.Context, h trust.Host) (*Conn, error) {
	conn, err := c.connect(ctx, h)
	var te *TransportError
	if err == nil || !errors.As(err, &te) || ctx.Err() != nil {
		return conn, err
	}
	moved, ok := c.relocate(ctx, h)
	if !ok {
		return nil, err
	}
	conn, err2 := c.connect(ctx, moved)
	if err2 != nil {
		return nil, err
	}
	if perr := c.Hosts.Put(moved); perr == nil {
		c.say("%s moved from %s to %s; saved the new address", h.Name, h.Address, moved.Address)
	}
	return conn, nil
}

func (c *Controller) connect(ctx context.Context, h trust.Host) (*Conn, error) {
	cc, err := transport.Dial(h.Address, transport.ClientTLS(c.ID, h.Fingerprint, nil))
	if err != nil {
		return nil, &TransportError{err}
	}
	hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	hello, err := wfpb.NewHandshakeClient(cc).Hello(hctx, &wfpb.HelloRequest{
		Version: version.Version, ProtocolMin: version.ProtocolMin, ProtocolMax: version.ProtocolMax, HostName: c.HostName,
	})
	if err != nil {
		cc.Close()
		if status.Code(err) == codes.PermissionDenied {
			return nil, fmt.Errorf("%s no longer accepts this controller: pair again with `workfarm pair %s`", h.Name, h.Address)
		}
		return nil, &TransportError{fmt.Errorf("connect to %s (%s): %w", h.Name, h.Address, err)}
	}
	c.offerUpdates(ctx, cc, h, hello)
	if hello.Protocol == 0 {
		cc.Close()
		return nil, fmt.Errorf("%s runs workfarm %s (protocol %d-%d), which shares no protocol version with this controller (%d-%d)",
			h.Name, hello.Version, hello.ProtocolMin, hello.ProtocolMax, version.ProtocolMin, version.ProtocolMax)
	}
	return &Conn{Host: h, Hello: hello, cc: cc, Store: wfpb.NewStoreClient(cc), Jobs: wfpb.NewJobsClient(cc)}, nil
}

// PairOptions controls Pair.
type PairOptions struct {
	Address string
	Name    string        // name to save the host under; default: its host name
	Timeout time.Duration // how long to wait for approval on the worker
}

// Pair asks the daemon at address to pair, shows the code to compare on the
// worker, waits for approval there and pins the daemon's certificate.
func (c *Controller) Pair(ctx context.Context, o PairOptions) (trust.Host, error) {
	if o.Timeout == 0 {
		o.Timeout = 10 * time.Minute
	}
	var seen string
	cc, err := transport.Dial(o.Address, transport.ClientTLS(c.ID, "", func(fp string) { seen = fp }))
	if err != nil {
		return trust.Host{}, err
	}
	defer cc.Close()
	pc := wfpb.NewPairingClient(cc)
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	resp, err := pc.Request(rctx, &wfpb.PairRequest{HostName: c.HostName})
	cancel()
	if err != nil {
		if strings.Contains(err.Error(), "certificate") || strings.Contains(err.Error(), "handshake") {
			return trust.Host{}, fmt.Errorf("the worker refused the connection: its pairing window is closed; run `workfarm pending --open` on the worker, then pair again (%v)", err)
		}
		return trust.Host{}, fmt.Errorf("pairing request to %s: %w", o.Address, err)
	}
	if !strings.EqualFold(resp.DaemonId, seen) {
		return trust.Host{}, fmt.Errorf("the worker's reported id does not match its certificate; refusing to pair")
	}
	code := identity.PairCode(c.ID.Fingerprint, seen)
	if code != resp.Code {
		return trust.Host{}, fmt.Errorf("pairing codes disagree (%s here, %s on the worker): something sits between the two machines", code, resp.Code)
	}
	name := o.Name
	if name == "" {
		name = resp.HostName
	}
	c.say("Worker %s (%s), id %s", resp.HostName, o.Address, identity.Short(seen))
	c.say("Pairing code: %s", code)
	c.say("On the worker, check that `workfarm pending` shows the same code, then run `workfarm approve %s`.", code)
	c.say("Waiting for approval...")
	deadline := time.Now().Add(o.Timeout)
	for {
		sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		st, err := pc.Status(sctx, &wfpb.PairStatusRequest{})
		cancel()
		if err == nil {
			switch st.State {
			case wfpb.PairState_PAIR_STATE_APPROVED:
				h := trust.Host{Name: name, Address: o.Address, Fingerprint: seen, PairedAt: time.Now().UTC()}
				if err := c.Hosts.Put(h); err != nil {
					return trust.Host{}, err
				}
				c.say("Paired with %s; saved as host %q.", resp.HostName, name)
				return h, nil
			case wfpb.PairState_PAIR_STATE_REJECTED:
				return trust.Host{}, fmt.Errorf("pairing was rejected on the worker")
			}
		} else if ctx.Err() != nil {
			return trust.Host{}, ctx.Err()
		}
		if time.Now().After(deadline) {
			return trust.Host{}, fmt.Errorf("no approval within %s", o.Timeout)
		}
		select {
		case <-ctx.Done():
			return trust.Host{}, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// Unpair forgets a host. The worker keeps its pin until unpaired there too,
// but this controller no longer trusts or contacts it.
func (c *Controller) Unpair(name string) (trust.Host, error) {
	return c.Hosts.Remove(name)
}

// ErrNoProject means no workfarm.toml was found.
var ErrNoProject = errors.New("no workfarm.toml in this folder or any folder above it")
