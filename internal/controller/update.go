package controller

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/grpc"

	"github.com/darchambault/workfarm/internal/execjob"
	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/release"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/version"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// Releases is where the controller keeps signed releases to offer.
func (c *Controller) Releases() release.Store {
	return release.Store{Dir: filepath.Join(c.Home, "releases")}
}

// offerUpdates offers a worker the newest signed releases this controller
// holds for its platform, right after Hello. It never fails the connection:
// problems are reported once and the command goes on.
func (c *Controller) offerUpdates(ctx context.Context, cc *grpc.ClientConn, h trust.Host, hello *wfpb.HelloResponse) {
	if hello.UpdateFailure != "" {
		c.say("warning: %s: %s", h.Name, hello.UpdateFailure)
	}
	if c.NoUpdates || hello.LauncherVersion == "" {
		return
	}
	for _, kind := range []string{release.KindDaemon, release.KindLauncher} {
		r, ok := c.Releases().Latest(kind, hello.Os, hello.Arch)
		if !ok {
			continue
		}
		current := hello.Version
		if kind == release.KindLauncher {
			current = hello.LauncherVersion
		}
		if version.Compare(r.Manifest.Version, current) <= 0 {
			continue
		}
		if err := c.offer(ctx, cc, h, r); err != nil {
			c.sayOnce(h, r, fmt.Sprintf("could not send %s %s to %s: %v", kind, r.Manifest.Version, h.Name, err))
		}
	}
}

func (c *Controller) offer(ctx context.Context, cc *grpc.ClientConn, h trust.Host, r release.Signed) error {
	uc := wfpb.NewUpdateClient(cc)
	octx, cancel := context.WithTimeout(ctx, 15*time.Second)
	reply, err := uc.Offer(octx, &wfpb.UpdateOffer{Manifest: r.Doc, Signature: r.Sig})
	cancel()
	if err != nil {
		return err
	}
	if !reply.Want {
		c.sayOnce(h, r, fmt.Sprintf("%s did not take %s %s: %s", h.Name, r.Manifest.Kind, r.Manifest.Version, reply.Reason))
		return nil
	}
	start := time.Now()
	st, err := upload(ctx, uc, r)
	if err != nil {
		return err
	}
	c.say("%s: sent %s %s (%s) in %s; it installs when the worker is idle (%s)", h.Name, r.Manifest.Kind, r.Manifest.Version,
		execjob.Bytes(r.Manifest.Size), time.Since(start).Round(time.Millisecond), st.State)
	return nil
}

func upload(ctx context.Context, uc wfpb.UpdateClient, r release.Signed) (*wfpb.UpdateStatus, error) {
	f, err := os.Open(r.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	uctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	stream, err := uc.Upload(uctx)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 1<<20)
	first := true
	for {
		n, rerr := f.Read(buf)
		if n > 0 || first {
			chunk := &wfpb.UpdateChunk{Data: buf[:n]}
			if first {
				chunk.Manifest, chunk.Signature = r.Doc, r.Sig
				first = false
			}
			if err := stream.Send(chunk); err != nil {
				_, err = stream.CloseAndRecv()
				return nil, err
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}
	return stream.CloseAndRecv()
}

// sayOnce reports a refused offer only the first time it is seen, so every
// command does not repeat it.
func (c *Controller) sayOnce(h trust.Host, r release.Signed, msg string) {
	path := filepath.Join(c.Home, "offers.json")
	seen := map[string]string{}
	fsutil.ReadJSON(path, &seen)
	key := h.Fingerprint + " " + r.Manifest.Kind + " " + r.Manifest.Version
	if seen[key] == msg {
		return
	}
	seen[key] = msg
	fsutil.WriteJSON(path, seen)
	c.say("%s", msg)
}

// UpdateStatus asks a worker how its updates stand, offering what this
// controller holds first.
func (c *Controller) UpdateStatus(ctx context.Context, h trust.Host) (*wfpb.UpdateStatus, *Conn, error) {
	conn, err := c.Connect(ctx, h)
	if err != nil {
		return nil, nil, err
	}
	st, err := wfpb.NewUpdateClient(conn.cc).Status(ctx, &wfpb.UpdateStatusRequest{})
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return st, conn, nil
}

// Rollback signs an instruction for h to go back to target and sends it.
func (c *Controller) Rollback(ctx context.Context, h trust.Host, signer release.Signer, target, reason string) (*wfpb.UpdateStatus, error) {
	conn, err := c.Connect(ctx, h)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	doc, sig, err := release.SignRollback(signer, release.Rollback{DaemonID: conn.Hello.DaemonId, Target: target, Reason: reason, Issued: time.Now().UTC()})
	if err != nil {
		return nil, err
	}
	return wfpb.NewUpdateClient(conn.cc).Rollback(ctx, &wfpb.RollbackRequest{Instruction: doc, Signature: sig})
}

// Prune lists the working copies of this controller on h unused for days
// (0: the worker's default), or, with remove set, removes those.
func (c *Controller) Prune(ctx context.Context, h trust.Host, days int, remove []string) (*wfpb.PruneResponse, error) {
	conn, err := c.Connect(ctx, h)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return wfpb.NewWorkerClient(conn.cc).Prune(ctx, &wfpb.PruneRequest{UnusedDays: int32(days), Remove: remove})
}
