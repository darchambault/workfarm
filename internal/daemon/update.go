package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/launcher"
	"github.com/darchambault/workfarm/internal/release"
	"github.com/darchambault/workfarm/internal/version"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// How long the daemon waits for an idle moment before it stops taking new
// jobs to install a staged update, and how long such a drain may last
// before it is abandoned until the next idle period.
const (
	idleFor    = 30 * time.Second
	drainAfter = 6 * time.Hour
	drainLimit = 6 * time.Hour
	maxRelease = 512 << 20
)

// ErrUpdating is the message prefix of a submission refused during an
// update; the controller retries.
const ErrUpdating = "updating"

type staged struct {
	kind, version string
	at            time.Time
	markBad       string // a rollback marks the version it leaves
	badReason     string
}

type updater struct {
	mu         sync.Mutex
	staged     *staged
	draining   time.Time // zero: taking jobs
	stopping   bool      // the launcher asked the daemon to exit
	lastSubmit time.Time
	note       string // what happened last, for Status
	quit       chan struct{}
	quitOnce   sync.Once
}

func (u *updater) exit() { u.quitOnce.Do(func() { close(u.quit) }) }

func (d *Daemon) layout() launcher.Layout {
	install := ""
	if d.cfg.Launcher != nil {
		install = d.cfg.Launcher.Install
	}
	return launcher.Layout{Install: install, Data: d.cfg.RootHome, GOOS: runtime.GOOS}
}

func (d *Daemon) releaseKeyFile() string { return filepath.Join(d.cfg.Home, "release.pub") }

// refuseJobs says why the daemon takes no new job right now, if it does not.
func (d *Daemon) refuseJobs() error {
	u := &d.upd
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastSubmit = time.Now()
	if u.stopping {
		return status.Error(codes.Unavailable, ErrUpdating+": this worker's daemon is restarting; retry shortly")
	}
	if !u.draining.IsZero() && u.staged != nil {
		return status.Errorf(codes.Unavailable, "%s: this worker is installing workfarm %s %s once its running jobs end; retry shortly", ErrUpdating, u.staged.kind, u.staged.version)
	}
	return nil
}

func (d *Daemon) busy() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.running)
}

// runUpdater installs staged updates at idle moments and handles the
// launcher's stop request.
func (d *Daemon) runUpdater(ctx context.Context) {
	cl := d.cfg.Launcher
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-cl.Stop():
			d.upd.mu.Lock()
			if !d.upd.stopping {
				d.cfg.Log.Printf("the launcher asked the daemon to stop; finishing %d jobs first", d.busy())
			}
			d.upd.stopping = true
			d.upd.mu.Unlock()
		case <-t.C:
		}
		if d.step(cl) {
			return
		}
	}
}

// step runs the update state machine once; it reports true once the daemon
// is exiting.
func (d *Daemon) step(cl *launcher.Client) bool {
	u := &d.upd
	n := d.busy()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stopping {
		if n == 0 {
			u.exit()
			return true
		}
		return false
	}
	s := u.staged
	if s == nil {
		return false
	}
	now := time.Now()
	if u.draining.IsZero() {
		idle := n == 0 && now.Sub(u.lastSubmit) > idleFor
		if !idle && now.Sub(s.at) < drainAfter {
			return false
		}
		u.draining = now
		d.cfg.Log.Printf("update: installing %s %s; taking no new jobs (%d running)", s.kind, s.version, n)
	}
	if n > 0 {
		if now.Sub(u.draining) > drainLimit {
			d.cfg.Log.Printf("update: jobs still running after %s; taking jobs again and retrying after the next idle period", drainLimit)
			u.draining = time.Time{}
			s.at = now
		}
		return false
	}
	err := cl.Swap(s.kind, s.version, s.markBad, s.badReason)
	if err != nil {
		u.note = fmt.Sprintf("the launcher refused %s %s: %v", s.kind, s.version, err)
		d.cfg.Log.Printf("update: %s", u.note)
		u.staged, u.draining = nil, time.Time{}
		return false
	}
	if s.kind == release.KindDaemon {
		d.cfg.Log.Printf("update: the launcher installs daemon %s; exiting", s.version)
		u.stopping = true
		u.exit()
		return true
	}
	// A new launcher takes over and then asks this daemon to stop. If it
	// does not, the old launcher restored itself: take jobs again.
	u.note = fmt.Sprintf("launcher %s is taking over", s.version)
	u.staged = nil
	go func() {
		time.Sleep(2 * time.Minute)
		u.mu.Lock()
		if !u.stopping {
			u.draining = time.Time{}
		}
		u.mu.Unlock()
	}()
	return false
}

// failureFor is the failed update controller cid has not heard of, if any,
// marking it heard.
func (d *Daemon) failureFor(cid string) string {
	if d.cfg.Launcher == nil {
		return ""
	}
	st := launcher.ReadState(d.layout())
	f := st.Failure
	if f == nil {
		return ""
	}
	key := f.Kind + " " + f.Version + " " + f.At.Format(time.RFC3339Nano)
	path := filepath.Join(d.cfg.Home, "update-reported.json")
	d.upd.mu.Lock()
	defer d.upd.mu.Unlock()
	seen := map[string]string{}
	fsutil.ReadJSON(path, &seen)
	if seen[cid] == key {
		return ""
	}
	seen[cid] = key
	fsutil.WriteJSON(path, seen)
	return fmt.Sprintf("the update to %s %s failed at %s and was rolled back to %s: %s",
		f.Kind, f.Version, f.At.Local().Format("Jan 02 15:04"), st.Active, f.Reason)
}

// ---- Update service --------------------------------------------------------

type updateSvc struct {
	wfpb.UnimplementedUpdateServer
	d *Daemon
}

// check verifies an offered release and decides whether this daemon wants
// it. ok false comes with the reason.
func (d *Daemon) check(doc, sig []byte) (release.Manifest, bool, string) {
	cl := d.cfg.Launcher
	m, err := release.VerifyManifest(d.releaseKey, doc, sig)
	if err != nil {
		return m, false, err.Error()
	}
	if m.OS != runtime.GOOS || m.Arch != runtime.GOARCH {
		return m, false, fmt.Sprintf("the release is for %s/%s; this worker is %s/%s", m.OS, m.Arch, runtime.GOOS, runtime.GOARCH)
	}
	if cl == nil {
		return m, false, "this daemon was not started by workfarm-launcher, which installs updates; run `workfarm install` on the worker"
	}
	current := version.Version
	if m.Kind == release.KindLauncher {
		current = cl.Launcher
	}
	if version.Compare(m.Version, current) <= 0 {
		return m, false, fmt.Sprintf("it runs %s %s already", m.Kind, current)
	}
	st := launcher.ReadState(d.layout())
	if why, bad := st.Bad[launcher.BadKey(m.Kind, m.Version)]; bad {
		return m, false, fmt.Sprintf("%s %s is marked bad here: %s", m.Kind, m.Version, why)
	}
	d.upd.mu.Lock()
	s := d.upd.staged
	d.upd.mu.Unlock()
	if s != nil && s.kind == m.Kind && version.Compare(s.version, m.Version) >= 0 {
		return m, false, fmt.Sprintf("%s %s is staged; it installs when the worker is idle", s.kind, s.version)
	}
	return m, true, ""
}

func (u *updateSvc) Offer(ctx context.Context, req *wfpb.UpdateOffer) (*wfpb.OfferReply, error) {
	d := u.d
	m, want, why := d.check(req.Manifest, req.Signature)
	if !want {
		return &wfpb.OfferReply{Reason: why}, nil
	}
	// Already on disk (sent before, or an earlier version kept): stage it.
	path := d.layout().Version(m.Kind, m.Version)
	if sum, size, err := release.HashFile(path); err == nil && sum == m.SHA256 && size == m.Size {
		d.stage(m, "", "")
		return &wfpb.OfferReply{Reason: fmt.Sprintf("%s %s was already on disk; it installs when the worker is idle", m.Kind, m.Version)}, nil
	}
	return &wfpb.OfferReply{Want: true}, nil
}

func (d *Daemon) stage(m release.Manifest, markBad, reason string) {
	d.upd.mu.Lock()
	defer d.upd.mu.Unlock()
	d.upd.staged = &staged{kind: m.Kind, version: m.Version, at: time.Now(), markBad: markBad, badReason: reason}
	d.upd.note = ""
	d.cfg.Log.Printf("update: staged %s %s", m.Kind, m.Version)
}

func (u *updateSvc) Upload(stream wfpb.Update_UploadServer) error {
	d := u.d
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	m, want, why := d.check(first.Manifest, first.Signature)
	if !want {
		return status.Errorf(codes.FailedPrecondition, "update refused: %s", why)
	}
	if m.Size > maxRelease {
		return status.Errorf(codes.InvalidArgument, "release is %d bytes; the limit is %d", m.Size, maxRelease)
	}
	final := d.layout().Version(m.Kind, m.Version)
	dir := filepath.Dir(final)
	tmp := dir + ".tmp"
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	defer os.RemoveAll(tmp)
	f, err := os.OpenFile(filepath.Join(tmp, filepath.Base(final)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	h := sha256.New()
	var n int64
	write := func(b []byte) error {
		n += int64(len(b))
		if n > m.Size {
			return status.Error(codes.InvalidArgument, "the upload is larger than the manifest says")
		}
		h.Write(b)
		_, err := f.Write(b)
		return err
	}
	err = write(first.Data)
	for err == nil {
		var c *wfpb.UpdateChunk
		c, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			err = nil
			break
		}
		if err == nil {
			err = write(c.Data)
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n != m.Size || hex.EncodeToString(h.Sum(nil)) != m.SHA256 {
		return status.Error(codes.InvalidArgument, "the upload does not match the signed hash and size")
	}
	os.WriteFile(filepath.Join(tmp, "manifest.json"), first.Manifest, 0o644)
	os.WriteFile(filepath.Join(tmp, "manifest.sig"), first.Signature, 0o644)
	os.RemoveAll(dir)
	if err := os.Rename(tmp, dir); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	d.stage(m, "", "")
	st, _ := u.Status(stream.Context(), nil)
	return stream.SendAndClose(st)
}

func (u *updateSvc) Status(ctx context.Context, _ *wfpb.UpdateStatusRequest) (*wfpb.UpdateStatus, error) {
	d := u.d
	out := &wfpb.UpdateStatus{Version: version.Version, ReleaseKey: release.KeyID(d.releaseKey), State: "idle"}
	if d.cfg.Launcher == nil {
		out.State = "not under the launcher: updates are off"
		return out, nil
	}
	out.LauncherVersion = d.cfg.Launcher.Launcher
	n := d.busy()
	d.upd.mu.Lock()
	if s := d.upd.staged; s != nil {
		out.Staged = s.kind + " " + s.version
		switch {
		case !d.upd.draining.IsZero():
			out.State = fmt.Sprintf("installing once %d running jobs end; taking no new jobs", n)
		default:
			out.State = "waiting for an idle moment"
		}
	}
	if d.upd.stopping {
		out.State = "restarting"
	}
	note := d.upd.note
	d.upd.mu.Unlock()
	st := launcher.ReadState(d.layout())
	for k, why := range st.Bad {
		out.Bad = append(out.Bad, &wfpb.BadVersion{Version: k, Reason: why})
	}
	sort.Slice(out.Bad, func(i, j int) bool { return out.Bad[i].Version < out.Bad[j].Version })
	if f := st.Failure; f != nil {
		out.LastFailure = fmt.Sprintf("%s %s at %s: %s", f.Kind, f.Version, f.At.Local().Format("Jan 02 15:04"), f.Reason)
	}
	if note != "" {
		out.LastFailure = strings.TrimSpace(out.LastFailure + "; " + note)
	}
	if ents, err := os.ReadDir(filepath.Join(d.layout().Install, "versions")); err == nil {
		for _, e := range ents {
			if e.IsDir() && !strings.HasSuffix(e.Name(), ".tmp") {
				out.OnDisk = append(out.OnDisk, e.Name())
			}
		}
	}
	return out, nil
}

func (u *updateSvc) Rollback(ctx context.Context, req *wfpb.RollbackRequest) (*wfpb.UpdateStatus, error) {
	d := u.d
	if d.cfg.Launcher == nil {
		return nil, status.Error(codes.FailedPrecondition, "this daemon was not started by workfarm-launcher")
	}
	r, err := release.VerifyRollback(d.releaseKey, d.id.Fingerprint, req.Instruction, req.Signature, time.Now())
	if err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	if r.Target == version.Version {
		return nil, status.Errorf(codes.FailedPrecondition, "it runs %s already", r.Target)
	}
	if _, err := os.Stat(d.layout().Version(release.KindDaemon, r.Target)); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "version %s is not on disk here", r.Target)
	}
	why := "rolled back to " + r.Target
	if r.Reason != "" {
		why += ": " + r.Reason
	}
	d.stage(release.Manifest{Kind: release.KindDaemon, Version: r.Target}, version.Version, why)
	return u.Status(ctx, nil)
}
