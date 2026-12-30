// Package daemon is the worker side: a gRPC server on mutual TLS that
// accepts snapshots into its store, runs allowlisted jobs through the
// worker's workgate, streams their logs and serves their outputs.
package daemon

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/darchambault/workfarm/internal/awake"
	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/identity"
	"github.com/darchambault/workfarm/internal/jobs"
	"github.com/darchambault/workfarm/internal/launcher"
	"github.com/darchambault/workfarm/internal/procguard"
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/release"
	"github.com/darchambault/workfarm/internal/store"
	"github.com/darchambault/workfarm/internal/tooling"
	"github.com/darchambault/workfarm/internal/transport"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/version"
	"github.com/darchambault/workfarm/internal/wfpb"
	"github.com/darchambault/workfarm/internal/wgstatus"
	"github.com/darchambault/workfarm/internal/workcopy"
)

// DefaultPort is the daemon's TCP port.
const DefaultPort = 47820

// Config is what a daemon needs to start.
type Config struct {
	Home     string // the daemon folder (home.Daemon)
	RootHome string // the data root, passed to `workfarm exec`
	Listen   string // host:port
	Workgate string // path to workgate; empty = look it up on PATH
	Exe      string // path to the workfarm binary, for `workfarm exec`
	Log      *log.Logger
	// NoAnnounce keeps the daemon off mDNS; manual host lists still work.
	NoAnnounce bool
	// Launcher is the workfarm-launcher that started the daemon, which
	// installs updates; nil when the daemon runs on its own.
	Launcher *launcher.Client
}

// Daemon is a running worker.
type Daemon struct {
	cfg      Config
	id       *identity.Identity
	trust    trust.Daemon
	blobs    store.Store
	hostName string

	queue queueReader

	releaseKey *ecdsa.PublicKey // nil: no updates accepted
	upd        updater

	mu      sync.Mutex
	running map[string]*proc // job id -> its live workgate process
	// submitMu is held for reading from a Submit's checks until its job is
	// in running, and for writing while Prune decides what to remove, so a
	// working copy is never removed under a job about to start.
	submitMu sync.RWMutex
	pruning  map[string]bool // working copy folders being removed
	// handMu makes a dispatcher's hand-overs one at a time, so that a repeat
	// finds the job the first one made.
	handMu sync.Mutex
}

// proc is a job's live workgate process.
type proc struct {
	gated   bool // workgate is the first process
	cmd     *exec.Cmd
	guard   *procguard.Guard // nil if the Job Object could not be set up
	ended   chan struct{}
	workDir string
}

// kill ends workgate and, through the guard, everything under it.
func (p *proc) kill() error {
	if p.guard != nil {
		if err := p.guard.Kill(); err == nil {
			return nil
		}
	}
	return p.cmd.Process.Kill()
}

// cancel ends the command first. Killed together with it, workgate leaves its
// entry behind, and the next job waits a minute for that to go stale; this way
// it gets a moment to clear up.
func (p *proc) cancel() error {
	if p.gated && p.guard != nil && p.guard.KillChildren() {
		select {
		case <-p.ended:
			return nil
		case <-time.After(gateGrace):
		}
	}
	return p.kill()
}

const gateGrace = 5 * time.Second

// New loads (or creates) the daemon's identity and folders.
func New(cfg Config) (*Daemon, error) {
	if cfg.Log == nil {
		cfg.Log = log.New(os.Stderr, "", log.LstdFlags)
	}
	host, _ := os.Hostname()
	id, err := identity.LoadOrCreate(cfg.Home, "daemon", "workfarm daemon "+host)
	if err != nil {
		return nil, err
	}
	d := &Daemon{
		cfg:      cfg,
		id:       id,
		trust:    trust.Daemon{Dir: cfg.Home},
		blobs:    store.Store{Dir: filepath.Join(cfg.Home, "store")},
		hostName: host,
		running:  map[string]*proc{},
		pruning:  map[string]bool{},
	}
	d.upd.quit = make(chan struct{})
	if d.releaseKey, err = release.LoadPublic(d.releaseKeyFile()); err != nil {
		return nil, err
	}
	d.blobs.CleanTemp()
	d.recover()
	return d, nil
}

func (d *Daemon) launcherVersion() string {
	if d.cfg.Launcher == nil {
		return ""
	}
	return d.cfg.Launcher.Launcher
}

// ID is the daemon's certificate fingerprint.
func (d *Daemon) ID() string { return d.id.Fingerprint }

func (d *Daemon) jobsDir() string { return filepath.Join(d.cfg.Home, "jobs") }

func (d *Daemon) jobDir(id string) jobs.Dir { return jobs.Dir(filepath.Join(d.jobsDir(), id)) }

// recover marks jobs that were queued or running when the daemon stopped as
// lost. Their workgate process died with the daemon (Job Object).
func (d *Daemon) recover() {
	entries, _ := os.ReadDir(d.jobsDir())
	for _, e := range entries {
		if !e.IsDir() || !jobs.ValidID(e.Name()) {
			continue
		}
		dir := d.jobDir(e.Name())
		if _, ok := dir.ReadEnd(); ok {
			continue
		}
		end := jobs.End{State: wfpb.JobState_JOB_STATE_LOST, ExitCode: -1, At: time.Now().UTC(),
			Reason: "the daemon stopped while the job was queued or running"}
		if r, ok := dir.ReadResult(); ok {
			// exec finished; only the daemon's own bookkeeping was missed.
			end = endFromResult(r)
		} else if c, ok := dir.ReadCancel(); ok {
			end = canceledEnd(dir, c)
		}
		dir.WriteEnd(end)
		if f, err := os.OpenFile(dir.LogPath(), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
			if end.State == wfpb.JobState_JOB_STATE_LOST {
				fmt.Fprintf(f, "[workfarm] job lost: %s\n", end.Reason)
			}
			f.Close()
		}
	}
}

func canceledEnd(dir jobs.Dir, c jobs.Cancel) jobs.End {
	when := "queued"
	if _, ok := dir.ReadStarted(); ok {
		when = "running"
	}
	return jobs.End{State: wfpb.JobState_JOB_STATE_CANCELED, ExitCode: -1, At: time.Now().UTC(),
		Reason: fmt.Sprintf("canceled from %s while %s", c.By, when)}
}

func endFromResult(r jobs.Result) jobs.End {
	e := jobs.End{ExitCode: r.ExitCode, Reason: r.Reason, At: time.Now().UTC()}
	if r.Phase == "command" {
		e.State = wfpb.JobState_JOB_STATE_FINISHED
	} else {
		e.State = wfpb.JobState_JOB_STATE_FAILED
	}
	return e
}

// Serve listens and serves until ctx ends.
func (d *Daemon) Serve(ctx context.Context) error {
	lis, err := net.Listen("tcp", d.cfg.Listen)
	if err != nil {
		return err
	}
	if !d.cfg.NoAnnounce {
		go d.announce(ctx, lis.Addr().(*net.TCPAddr).Port)
	}
	return d.ServeListener(ctx, lis)
}

// ServeListener serves on lis until ctx ends.
func (d *Daemon) ServeListener(ctx context.Context, lis net.Listener) error {
	tlsCfg := transport.ServerTLS(d.id, func(fp string) bool {
		if d.trust.IsPinned(fp) {
			return true
		}
		if d.trust.WindowOpen() {
			return true
		}
		d.cfg.Log.Printf("refused unknown controller %s (pairing window closed; open it with `workfarm pending --open`)", identity.Short(fp))
		return false
	})
	srv := grpc.NewServer(transport.ServerOptions(tlsCfg,
		grpc.UnaryInterceptor(d.unaryGuard),
		grpc.StreamInterceptor(d.streamGuard),
	)...)
	wfpb.RegisterHandshakeServer(srv, &handshake{d: d})
	wfpb.RegisterPairingServer(srv, &pairing{d: d})
	wfpb.RegisterStoreServer(srv, &storeSvc{d: d})
	wfpb.RegisterJobsServer(srv, &jobsSvc{d: d})
	wfpb.RegisterWorkerServer(srv, &workerSvc{d: d})
	wfpb.RegisterUpdateServer(srv, &updateSvc{d: d})
	d.cfg.Log.Printf("workfarm daemon %s listening on %s, id %s", version.Version, lis.Addr(), identity.Short(d.id.Fingerprint))
	if d.releaseKey == nil {
		d.cfg.Log.Printf("no release key is set (%s): updates are refused", d.releaseKeyFile())
	}
	go func() {
		select {
		case <-ctx.Done():
		case <-d.upd.quit:
		}
		stopped := make(chan struct{})
		go func() { srv.GracefulStop(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			srv.Stop()
		}
	}()
	if cl := d.cfg.Launcher; cl != nil {
		go d.runUpdater(ctx)
		if tcp, ok := lis.Addr().(*net.TCPAddr); ok {
			if err := cl.Ready(tcp.Port); err != nil {
				d.cfg.Log.Printf("tell the launcher the daemon is ready: %v", err)
			}
		}
	}
	err := srv.Serve(lis)
	select {
	case <-d.upd.quit:
		return nil
	default:
	}
	return err
}

// pairingOnly are the methods an unpinned controller may call, and only
// because the handshake let it through while the window was open.
func pairingOnly(method string) bool {
	return strings.HasPrefix(method, "/workfarm.v1.Pairing/")
}

func (d *Daemon) authorize(ctx context.Context, method string) error {
	fp, ok := transport.PeerFingerprint(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "no client certificate")
	}
	if pairingOnly(method) || d.trust.IsPinned(fp) {
		return nil
	}
	d.cfg.Log.Printf("refused %s from unpaired controller %s at %s", method, identity.Short(fp), transport.PeerAddr(ctx))
	return status.Error(codes.PermissionDenied, "this controller is not paired with this worker")
}

func (d *Daemon) unaryGuard(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	if err := d.authorize(ctx, info.FullMethod); err != nil {
		return nil, err
	}
	return h(ctx, req)
}

func (d *Daemon) streamGuard(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	if err := d.authorize(ss.Context(), info.FullMethod); err != nil {
		return err
	}
	return h(srv, ss)
}

func peerID(ctx context.Context) string {
	fp, _ := transport.PeerFingerprint(ctx)
	return fp
}

// ---- Handshake -------------------------------------------------------------

type handshake struct {
	wfpb.UnimplementedHandshakeServer
	d *Daemon
}

func (h *handshake) Hello(ctx context.Context, req *wfpb.HelloRequest) (*wfpb.HelloResponse, error) {
	return &wfpb.HelloResponse{
		Version:         version.Version,
		ProtocolMin:     version.ProtocolMin,
		ProtocolMax:     version.ProtocolMax,
		Protocol:        version.Negotiate(req.ProtocolMin, req.ProtocolMax),
		DaemonId:        h.d.id.Fingerprint,
		HostName:        h.d.hostName,
		Os:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		LauncherVersion: h.d.launcherVersion(),
		ReleaseKey:      release.KeyID(h.d.releaseKey),
		UpdateFailure:   h.d.failureFor(peerID(ctx)),
	}, nil
}

// ---- Pairing ---------------------------------------------------------------

type pairing struct {
	wfpb.UnimplementedPairingServer
	d *Daemon
}

func (p *pairing) Request(ctx context.Context, req *wfpb.PairRequest) (*wfpb.PairResponse, error) {
	fp := peerID(ctx)
	code := identity.PairCode(fp, p.d.id.Fingerprint)
	resp := &wfpb.PairResponse{Code: code, DaemonId: p.d.id.Fingerprint, HostName: p.d.hostName}
	if p.d.trust.IsPinned(fp) {
		return resp, nil
	}
	name := sanitizeLine(req.HostName, 64)
	r, err := p.d.trust.AddRequest(trust.Request{Fingerprint: fp, HostName: name, Code: code, RequestedAt: time.Now().UTC()})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "record pairing request: %v", err)
	}
	if r.State == trust.Rejected {
		return nil, status.Error(codes.PermissionDenied, "pairing was rejected on the worker")
	}
	p.d.cfg.Log.Printf("pairing request from %q at %s: code %s; approve on this machine with `workfarm approve %s`",
		name, transport.PeerAddr(ctx), code, code)
	return resp, nil
}

func (p *pairing) Status(ctx context.Context, _ *wfpb.PairStatusRequest) (*wfpb.PairStatusResponse, error) {
	fp := peerID(ctx)
	if p.d.trust.IsPinned(fp) {
		return &wfpb.PairStatusResponse{State: wfpb.PairState_PAIR_STATE_APPROVED}, nil
	}
	if r, ok := p.d.trust.Request(fp); ok && r.State == trust.Rejected {
		return &wfpb.PairStatusResponse{State: wfpb.PairState_PAIR_STATE_REJECTED}, nil
	}
	return &wfpb.PairStatusResponse{State: wfpb.PairState_PAIR_STATE_PENDING}, nil
}

// sanitizeLine keeps a peer-supplied name printable and short.
func sanitizeLine(s string, max int) string {
	var b strings.Builder
	for _, c := range s {
		if c >= 0x20 && c != 0x7f {
			b.WriteRune(c)
		}
		if b.Len() >= max {
			break
		}
	}
	return b.String()
}

// ---- Store -----------------------------------------------------------------

type storeSvc struct {
	wfpb.UnimplementedStoreServer
	d *Daemon
}

func (s *storeSvc) HaveBlobs(ctx context.Context, req *wfpb.HaveBlobsRequest) (*wfpb.HaveBlobsResponse, error) {
	for _, h := range req.Hashes {
		if !store.ValidHash(h) {
			return nil, status.Errorf(codes.InvalidArgument, "invalid hash %q", h)
		}
	}
	return &wfpb.HaveBlobsResponse{Missing: s.d.blobs.Missing(req.Hashes)}, nil
}

func (s *storeSvc) PutBlobs(stream wfpb.Store_PutBlobsServer) error {
	r := s.d.blobs.NewReceiver()
	defer r.Close()
	for {
		c, err := stream.Recv()
		if err == io.EOF {
			return stream.SendAndClose(&wfpb.PutBlobsResponse{Received: uint32(r.Stored)})
		}
		if err != nil {
			return err
		}
		if err := r.Add(c); err != nil {
			if errors.Is(err, store.ErrHashMismatch) {
				// Dropped; the controller sees it still missing and resends.
				s.d.cfg.Log.Printf("dropped corrupt blob from %s: %v", identity.Short(peerID(stream.Context())), err)
				continue
			}
			return status.Errorf(codes.Internal, "store blob: %v", err)
		}
	}
}

func (s *storeSvc) OutputManifest(ctx context.Context, req *wfpb.OutputManifestRequest) (*wfpb.Manifest, error) {
	dir, _, err := s.d.ownJob(ctx, req.JobId)
	if err != nil {
		return nil, err
	}
	m, err := dir.ReadOutputs()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read outputs: %v", err)
	}
	return m, nil
}

func (s *storeSvc) GetBlobs(req *wfpb.GetBlobsRequest, stream wfpb.Store_GetBlobsServer) error {
	// Any paired controller may read any blob it can name. Blobs are named
	// by content hash, and every peer here is a controller the worker's
	// owner approved.
	for _, h := range req.Hashes {
		if !store.ValidHash(h) {
			return status.Errorf(codes.InvalidArgument, "invalid hash %q", h)
		}
		if err := s.d.blobs.SendBlob(h, stream.Send); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return status.Errorf(codes.NotFound, "blob %s not in the worker store", h[:12])
			}
			return err
		}
	}
	return nil
}

// ---- Jobs ------------------------------------------------------------------

type jobsSvc struct {
	wfpb.UnimplementedJobsServer
	d *Daemon
}

var slugUnsafe = regexp.MustCompile(`[^a-z0-9._-]+`)

// WorkSlug names the working copy of one controller's source folder. It is
// also the workgate resource that serializes jobs on that copy.
func WorkSlug(controllerID, sourcePath string) string {
	p := strings.ReplaceAll(sourcePath, "\\", "/")
	base := strings.ToLower(p[strings.LastIndex(strings.TrimRight(p, "/"), "/")+1:])
	base = strings.Trim(slugUnsafe.ReplaceAllString(strings.TrimRight(base, "/"), "-"), "-._")
	if len(base) > 32 {
		base = base[:32]
	}
	if base == "" {
		base = "root"
	}
	sum := sha256.Sum256([]byte(strings.ToLower(controllerID) + "\x00" + strings.ToLower(p)))
	return "wf-" + base + "-" + hex.EncodeToString(sum[:4])
}

func (j *jobsSvc) Submit(ctx context.Context, req *wfpb.SubmitRequest) (*wfpb.SubmitResponse, error) {
	d := j.d
	cid := peerID(ctx)
	if len(req.Command) == 0 {
		return nil, status.Error(codes.InvalidArgument, "no command")
	}
	handed := req.JobId != ""
	if handed {
		d.handMu.Lock()
		defer d.handMu.Unlock()
		if known, err := d.known(cid, req); known != nil || err != nil {
			return known, err
		}
	}
	if err := d.refuseJobs(); err != nil {
		return nil, err
	}
	if req.Source == nil || req.Source.Path == "" {
		return nil, status.Error(codes.InvalidArgument, "no source folder")
	}
	if req.Snapshot == nil {
		return nil, status.Error(codes.InvalidArgument, "no snapshot")
	}
	if err := workcopy.Validate(req.Snapshot, nil); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "snapshot: %v", err)
	}
	var missing []string
	for _, f := range req.Snapshot.Files {
		if !d.blobs.Has(f.Hash) {
			missing = append(missing, f.Path)
		}
	}
	if len(missing) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "%d snapshot files are not in the worker store yet (first: %s)", len(missing), missing[0])
	}

	// The allowlist comes from the snapshot's own workfarm.toml.
	var cfgEntry *wfpb.FileEntry
	for _, f := range req.Snapshot.Files {
		if f.Path == project.FileName {
			cfgEntry = f
		}
	}
	if cfgEntry == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "the snapshot has no %s, so no command is allowed", project.FileName)
	}
	cfgData, err := os.ReadFile(d.blobs.Path(cfgEntry.Hash))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read %s: %v", project.FileName, err)
	}
	cfg, err := project.Parse(project.FileName, cfgData)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
	}
	if err := workcopy.Validate(req.Snapshot, cfg); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "snapshot: %v", err)
	}
	entry, ok := cfg.Match(req.Command)
	if !ok {
		d.cfg.Log.Printf("refused command from %s: not allowlisted: %q", identity.Short(cid), req.Command)
		return nil, status.Errorf(codes.PermissionDenied, "command is not allowlisted in %s: add an [[allow]] entry", project.FileName)
	}
	resolved, err := entry.ResolveUnity(func(rel string) ([]byte, error) {
		for _, f := range req.Snapshot.Files {
			if f.Path == rel {
				return os.ReadFile(d.blobs.Path(f.Hash))
			}
		}
		return nil, fmt.Errorf("the snapshot has no %s", rel)
	})
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
	}
	if lacks := resolved.Missing(tooling.MachineOf(d.machineStatus())); len(lacks) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "[[allow]] %q needs what this worker lacks: %s", entry.Name, strings.Join(lacks, "; "))
	}
	pulls := append([]string{}, entry.Pull...)
	for _, p := range req.Pulls {
		rel, err := project.CleanRel(p)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "pull: %v", err)
		}
		pulls = append(pulls, rel)
	}
	// The dispatcher has the locks, so a job it hands over needs no workgate.
	// Where there still is one, other programs may be using it, and the job
	// goes through it as well.
	wg, err := d.workgatePath()
	if err != nil && !handed {
		return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
	}

	slug := WorkSlug(cid, req.Source.Path)
	d.submitMu.RLock()
	defer d.submitMu.RUnlock()
	if d.isPruning(filepath.Join(d.cfg.Home, "work", identity.Short(cid), slug)) {
		return nil, status.Errorf(codes.Unavailable, "the working copy %s is being removed by workfarm prune; run again in a moment", slug)
	}
	resources := append([]string{slug}, entry.Resources...)
	var gateFlags []string
	tags := 0
	for _, c := range req.Claims {
		name, flags, err := wgstatus.Args(strings.ToLower(c.Resource), c.Shared)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		if len(flags) == 2 {
			tags++
		}
		if gateFlags = append(gateFlags, flags...); name != "" && !slices.ContainsFunc(resources, func(r string) bool { return strings.EqualFold(r, name) }) {
			resources = append(resources, name)
		}
	}
	if len(resources)+tags > 4 && wg != "" {
		return nil, status.Errorf(codes.InvalidArgument, "the job needs too many resources: %s (workgate takes up to 4 with tags and the working copy)", strings.Join(append(resources, gateFlags...), ", "))
	}
	ctrl, _ := d.trust.Controller(cid)
	job := &jobs.Job{
		ID:             jobs.NewID(),
		ControllerID:   cid,
		ControllerHost: ctrl.HostName,
		SourcePath:     sanitizeLine(req.Source.Path, 1024),
		Branch:         sanitizeLine(req.Source.Branch, 256),
		Commit:         sanitizeLine(req.Source.Commit, 64),
		Dirty:          req.Source.Dirty,
		Command:        req.Command,
		AllowName:      entry.Name,
		WorkSlug:       slug,
		WorkDir:        filepath.Join(d.cfg.Home, "work", identity.Short(cid), slug),
		Resources:      resources,
		GateFlags:      gateFlags,
		Pulls:          pulls,
		Created:        time.Now().UTC(),
		Attempt:        int(req.Attempt),
	}
	if handed {
		job.ID = req.JobId
	}
	// Beside the working copy: what prune shows, and when it was last used.
	os.MkdirAll(filepath.Dir(job.WorkDir), 0o755)
	fsutil.WriteAtomic(job.WorkDir+sourceSuffix, []byte(job.SourcePath), 0o644)
	dir := d.jobDir(job.ID)
	if handed { // an earlier attempt that has ended
		if err := os.RemoveAll(string(dir)); err != nil {
			return nil, status.Errorf(codes.Unavailable, "clear the earlier attempt: %v", err)
		}
	}
	if err := os.MkdirAll(string(dir), 0o755); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if err := fsutil.WriteAtomic(dir.ConfigPath(), cfgData, 0o644); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if err := dir.WriteSnapshot(req.Snapshot); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if err := dir.WriteJob(job); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if err := d.start(job, dir, wg); err != nil {
		dir.WriteEnd(jobs.End{State: wfpb.JobState_JOB_STATE_FAILED, ExitCode: -1, Reason: err.Error(), At: time.Now().UTC()})
		return nil, status.Errorf(codes.Internal, "start the job: %v", err)
	}
	d.cfg.Log.Printf("job %s from %s: %s (%s) in %s", job.ID, ctrl.HostName, entry.Name, strings.Join(job.Command, " "), slug)
	return &wfpb.SubmitResponse{JobId: job.ID, AllowName: entry.Name, WorkSlug: slug}, nil
}

// known answers a hand-over of a job the worker already has: the same answer
// for the same attempt, and a refusal while another attempt still runs.
func (d *Daemon) known(cid string, req *wfpb.SubmitRequest) (*wfpb.SubmitResponse, error) {
	if !jobs.ValidID(req.JobId) || req.Attempt < 1 {
		return nil, status.Errorf(codes.InvalidArgument, "invalid job id %q or attempt %d", req.JobId, req.Attempt)
	}
	dir := d.jobDir(req.JobId)
	job, err := dir.ReadJob()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read job %s: %v", req.JobId, err)
	}
	if !strings.EqualFold(job.ControllerID, cid) || job.Attempt == 0 {
		return nil, status.Errorf(codes.AlreadyExists, "the worker has another job %s", req.JobId)
	}
	if job.Attempt == int(req.Attempt) {
		return &wfpb.SubmitResponse{JobId: job.ID, AllowName: job.AllowName, WorkSlug: job.WorkSlug}, nil
	}
	if _, ended := dir.ReadEnd(); !ended {
		return nil, status.Errorf(codes.Unavailable, "attempt %d of job %s has not ended", job.Attempt, job.ID)
	}
	return nil, nil
}

func (d *Daemon) workgatePath() (string, error) {
	if d.cfg.Workgate != "" {
		return d.cfg.Workgate, nil
	}
	p, err := exec.LookPath("workgate")
	if err != nil {
		return "", fmt.Errorf("workgate is not installed on this worker (not on PATH)")
	}
	if wgstatus.StandIn(p) {
		return "", fmt.Errorf("workfarm has replaced workgate on this worker: send jobs through the dispatcher")
	}
	return p, nil
}

// start launches `workgate run <resources> --label ... -- workfarm exec`, or
// exec alone if workgate is empty.
// Its output, and that of exec and the command, go to the job's log.
func (d *Daemon) start(job *jobs.Job, dir jobs.Dir, workgate string) error {
	logf, err := os.OpenFile(dir.LogPath(), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	label := fmt.Sprintf("workfarm: %s, %s", job.ControllerHost, job.SourcePath)
	if job.Branch != "" {
		label += ", " + job.Branch
	}
	args := append([]string{"run", strings.Join(job.Resources, ","), "--label", label}, job.GateFlags...)
	args = append(args, "--", d.cfg.Exe, "exec", "--home", d.cfg.RootHome, job.ID)
	cmd := exec.Command(workgate, args...)
	if workgate == "" {
		cmd = exec.Command(d.cfg.Exe, "exec", "--home", d.cfg.RootHome, job.ID)
	}
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.Dir = string(dir)
	procguard.Setup(cmd)
	if err := cmd.Start(); err != nil {
		logf.Close()
		return err
	}
	guard, gerr := procguard.New(cmd.Process)
	if gerr != nil {
		d.cfg.Log.Printf("job %s: could not tie workgate to the daemon's lifetime: %v", job.ID, gerr)
	}
	p := &proc{gated: workgate != "", cmd: cmd, guard: guard, ended: make(chan struct{}), workDir: job.WorkDir}
	d.mu.Lock()
	d.running[job.ID] = p
	d.mu.Unlock()
	release := awake.Hold()
	go func() {
		defer release()
		err := cmd.Wait()
		if guard != nil {
			guard.Close()
		}
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			code = -1
		}
		end := jobs.End{At: time.Now().UTC()}
		if r, ok := dir.ReadResult(); ok {
			end = endFromResult(r)
		} else if c, ok := dir.ReadCancel(); ok {
			end = canceledEnd(dir, c)
			fmt.Fprintf(logf, "[workfarm] %s\n", end.Reason)
		} else if _, started := dir.ReadStarted(); started {
			end.State, end.ExitCode = wfpb.JobState_JOB_STATE_FAILED, code
			end.Reason = fmt.Sprintf("workfarm exec ended without a result (exit %d)", code)
		} else {
			end.State, end.ExitCode = wfpb.JobState_JOB_STATE_FAILED, code
			end.Reason = fmt.Sprintf("exited %d before the job started", code)
		}
		if end.Reason != "" && end.State == wfpb.JobState_JOB_STATE_FAILED {
			if _, ok := dir.ReadResult(); !ok {
				fmt.Fprintf(logf, "[workfarm] %s\n", end.Reason)
			}
		}
		logf.Close()
		dir.WriteEnd(end)
		d.mu.Lock()
		delete(d.running, job.ID)
		d.mu.Unlock()
		close(p.ended)
		d.cfg.Log.Printf("job %s ended: %s, exit %d", job.ID, end.State, end.ExitCode)
	}()
	return nil
}

// ownJob resolves a job id that belongs to the calling controller.
func (d *Daemon) ownJob(ctx context.Context, id string) (jobs.Dir, *jobs.Job, error) {
	if !jobs.ValidID(id) {
		return "", nil, status.Errorf(codes.InvalidArgument, "invalid job id %q", id)
	}
	dir := d.jobDir(id)
	job, err := dir.ReadJob()
	if err != nil {
		return "", nil, status.Errorf(codes.NotFound, "no job %s on this worker", id)
	}
	if !strings.EqualFold(job.ControllerID, peerID(ctx)) {
		return "", nil, status.Errorf(codes.NotFound, "no job %s on this worker", id)
	}
	return dir, job, nil
}

func (d *Daemon) info(dir jobs.Dir, job *jobs.Job) *wfpb.JobInfo {
	in := &wfpb.JobInfo{
		Id:          job.ID,
		State:       wfpb.JobState_JOB_STATE_QUEUED,
		AllowName:   job.AllowName,
		WorkSlug:    job.WorkSlug,
		CreatedUnix: job.Created.Unix(),
		Command:     job.Command,
		SourcePath:  job.SourcePath,
		Branch:      job.Branch,
		Commit:      job.Commit,
		Attempt:     int32(job.Attempt),
	}
	if s, ok := dir.ReadStarted(); ok {
		in.State = wfpb.JobState_JOB_STATE_RUNNING
		in.StartedUnix = s.At.Unix()
	}
	if e, ok := dir.ReadEnd(); ok {
		in.State, in.ExitCode, in.Reason, in.EndedUnix = e.State, int32(e.ExitCode), e.Reason, e.At.Unix()
	}
	return in
}

func (j *jobsSvc) Get(ctx context.Context, req *wfpb.GetJobRequest) (*wfpb.JobInfo, error) {
	dir, job, err := j.d.ownJob(ctx, req.JobId)
	if err != nil {
		return nil, err
	}
	return j.d.info(dir, job), nil
}

// Cancel stops a queued or running job and waits for it to end.
func (j *jobsSvc) Cancel(ctx context.Context, req *wfpb.CancelJobRequest) (*wfpb.JobInfo, error) {
	d := j.d
	dir, job, err := d.ownJob(ctx, req.JobId)
	if err != nil {
		return nil, err
	}
	if _, ended := dir.ReadEnd(); ended {
		return d.info(dir, job), nil
	}
	d.mu.Lock()
	p := d.running[job.ID]
	d.mu.Unlock()
	if p == nil {
		// Between its end and the end record; it is ending anyway.
		return d.info(dir, job), nil
	}
	by := job.ControllerHost
	if by == "" {
		by = identity.Short(job.ControllerID)
	}
	if err := dir.WriteCancel(jobs.Cancel{By: by, At: time.Now().UTC()}); err != nil {
		return nil, status.Errorf(codes.Internal, "record the cancel: %v", err)
	}
	d.cfg.Log.Printf("job %s: canceled from %s", job.ID, by)
	if err := p.cancel(); err != nil {
		d.cfg.Log.Printf("job %s: stop workgate: %v", job.ID, err)
	}
	select {
	case <-p.ended:
	case <-time.After(10 * time.Second):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return d.info(dir, job), nil
}

// List returns the caller's jobs, newest first.
func (j *jobsSvc) List(ctx context.Context, req *wfpb.ListJobsRequest) (*wfpb.ListJobsResponse, error) {
	d := j.d
	cid := peerID(ctx)
	limit := int(req.Limit)
	if limit <= 0 {
		limit = 50
	}
	if req.HandedOver {
		return d.handedOver(cid, req.JobIds), nil
	}
	entries, _ := os.ReadDir(d.jobsDir())
	resp := &wfpb.ListJobsResponse{}
	// Job ids start with their creation time, so name order is age order.
	for i := len(entries) - 1; i >= 0 && len(resp.Jobs) < limit; i-- {
		e := entries[i]
		if !e.IsDir() || !jobs.ValidID(e.Name()) {
			continue
		}
		dir := d.jobDir(e.Name())
		job, err := dir.ReadJob()
		if err != nil || !strings.EqualFold(job.ControllerID, cid) {
			continue
		}
		resp.Jobs = append(resp.Jobs, d.info(dir, job))
	}
	return resp, nil
}

// handedOver lists a dispatcher's jobs that have not ended, and those in ids.
func (d *Daemon) handedOver(cid string, ids []string) *wfpb.ListJobsResponse {
	want := map[string]bool{}
	d.mu.Lock()
	for id := range d.running {
		want[id] = true
	}
	d.mu.Unlock()
	for _, id := range ids {
		if jobs.ValidID(id) {
			want[id] = true
		}
	}
	resp := &wfpb.ListJobsResponse{}
	for id := range want {
		dir := d.jobDir(id)
		job, err := dir.ReadJob()
		if err == nil && job.Attempt > 0 && strings.EqualFold(job.ControllerID, cid) {
			resp.Jobs = append(resp.Jobs, d.info(dir, job))
		}
	}
	return resp
}

// Attach replays the log from the start, then follows it until the job has
// ended and every byte has been sent. With no_follow it stops after the log
// so far, sending the end only if the job has ended.
func (j *jobsSvc) Attach(req *wfpb.AttachRequest, stream wfpb.Jobs_AttachServer) error {
	dir, _, err := j.d.ownJob(stream.Context(), req.JobId)
	if err != nil {
		return err
	}
	var f *os.File
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	buf := make([]byte, 64<<10)
	for {
		if f == nil {
			f, _ = os.Open(dir.LogPath())
		}
		// Check for the end before reading, so the read that follows sees
		// everything written before the job ended.
		end, ended := dir.ReadEnd()
		if f != nil {
			for {
				n, err := f.Read(buf)
				if n > 0 {
					if serr := stream.Send(&wfpb.AttachEvent{Event: &wfpb.AttachEvent_Output{Output: append([]byte(nil), buf[:n]...)}}); serr != nil {
						return serr
					}
				}
				if err == io.EOF || n == 0 {
					break
				}
				if err != nil {
					return status.Errorf(codes.Internal, "read log: %v", err)
				}
			}
		}
		if ended {
			return stream.Send(&wfpb.AttachEvent{Event: &wfpb.AttachEvent_End{End: &wfpb.JobEnd{
				State: end.State, ExitCode: int32(end.ExitCode), Reason: end.Reason}}})
		}
		if req.NoFollow {
			return nil
		}
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
