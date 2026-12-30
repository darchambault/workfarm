// Package jobs holds the on-disk record of a job on the worker, shared by
// the daemon, which owns the job, and `workfarm exec`, which runs it inside
// the workgate hold.
//
// Layout of <daemon>/jobs/<id>/:
//
//	job.json      what to run and where (written at submit)
//	snapshot.pb   the snapshot manifest
//	workfarm.toml the project configuration taken from the snapshot
//	log           stdout and stderr of workgate, exec and the command
//	started.json  written by exec once it holds the resources
//	result.json   written by exec when the command (or prepare) ends
//	outputs.pb    the files under the pull paths, hashed into the store
//	cancel.json   written by the daemon when a controller cancels the job
//	end.json      written by the daemon: the job's final state
package jobs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// Job is job.json.
type Job struct {
	ID             string    `json:"id"`
	ControllerID   string    `json:"controller_id"`
	ControllerHost string    `json:"controller_host"`
	SourcePath     string    `json:"source_path"`
	Branch         string    `json:"branch,omitempty"`
	Commit         string    `json:"commit,omitempty"`
	Dirty          bool      `json:"dirty,omitempty"`
	Command        []string  `json:"command"`
	AllowName      string    `json:"allow_name"`
	WorkSlug       string    `json:"work_slug"`
	WorkDir        string    `json:"work_dir"`
	Resources      []string  `json:"resources"`
	GateFlags      []string  `json:"gate_flags,omitempty"` // the claims workgate takes as flags
	Pulls          []string  `json:"pulls,omitempty"`
	Created        time.Time `json:"created"`
	// Attempt is set for a job a dispatcher handed over.
	Attempt int `json:"attempt,omitempty"`
}

// Started is started.json.
type Started struct {
	At time.Time `json:"at"`
}

// Result is result.json: how the command, or the step before it, ended.
type Result struct {
	// Phase is the step that ended the job: "materialize", "prepare",
	// "command" or "outputs".
	Phase    string    `json:"phase"`
	ExitCode int       `json:"exit_code"`
	Reason   string    `json:"reason,omitempty"`
	Ended    time.Time `json:"ended"`
}

// End is end.json: the job's final state as the daemon recorded it.
type End struct {
	State    wfpb.JobState `json:"state"`
	ExitCode int           `json:"exit_code"`
	Reason   string        `json:"reason,omitempty"`
	At       time.Time     `json:"at"`
}

// Cancel is cancel.json: who stopped the job, and when.
type Cancel struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// Dir is a job's folder.
type Dir string

func (d Dir) path(name string) string { return filepath.Join(string(d), name) }

// LogPath is the job's log file.
func (d Dir) LogPath() string { return d.path("log") }

// ConfigPath is the project's workfarm.toml as the snapshot carried it.
func (d Dir) ConfigPath() string { return d.path("workfarm.toml") }

func (d Dir) WriteJob(j *Job) error        { return fsutil.WriteJSON(d.path("job.json"), j) }
func (d Dir) ReadJob() (*Job, error)       { var j Job; return &j, fsutil.ReadJSON(d.path("job.json"), &j) }
func (d Dir) WriteStarted(s Started) error { return fsutil.WriteJSON(d.path("started.json"), s) }
func (d Dir) WriteResult(r Result) error   { return fsutil.WriteJSON(d.path("result.json"), r) }
func (d Dir) WriteEnd(e End) error         { return fsutil.WriteJSON(d.path("end.json"), e) }
func (d Dir) WriteCancel(c Cancel) error   { return fsutil.WriteJSON(d.path("cancel.json"), c) }

// ReadCancel reports whether the job was canceled.
func (d Dir) ReadCancel() (Cancel, bool) {
	var c Cancel
	err := fsutil.ReadJSON(d.path("cancel.json"), &c)
	return c, err == nil
}

// ReadStarted returns started.json, if exec got that far.
func (d Dir) ReadStarted() (Started, bool) {
	var s Started
	return s, fsutil.ReadJSON(d.path("started.json"), &s) == nil
}

// ReadResult returns result.json, if exec wrote one.
func (d Dir) ReadResult() (Result, bool) {
	var r Result
	return r, fsutil.ReadJSON(d.path("result.json"), &r) == nil
}

// ReadEnd returns end.json, if the job has ended.
func (d Dir) ReadEnd() (End, bool) {
	var e End
	return e, fsutil.ReadJSON(d.path("end.json"), &e) == nil
}

func (d Dir) WriteSnapshot(m *wfpb.Manifest) error  { return writeProto(d.path("snapshot.pb"), m) }
func (d Dir) ReadSnapshot() (*wfpb.Manifest, error) { return readManifest(d.path("snapshot.pb")) }
func (d Dir) WriteOutputs(m *wfpb.Manifest) error   { return writeProto(d.path("outputs.pb"), m) }

// ReadOutputs returns the output manifest; a job without pulls, or one that
// ended before its outputs were collected, has an empty one.
func (d Dir) ReadOutputs() (*wfpb.Manifest, error) {
	m, err := readManifest(d.path("outputs.pb"))
	if errors.Is(err, os.ErrNotExist) {
		return &wfpb.Manifest{}, nil
	}
	return m, err
}

func writeProto(path string, m proto.Message) error {
	data, err := proto.Marshal(m)
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(path, data, 0o644)
}

func readManifest(path string) (*wfpb.Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m wfpb.Manifest
	return &m, proto.Unmarshal(data, &m)
}

// NewID returns a sortable, readable job id such as 20261207-153012-a1b2c3.
func NewID() string {
	var b [3]byte
	rand.Read(b[:])
	return time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}

// ValidID reports whether id has the shape NewID produces, so it can be
// used as a folder name.
func ValidID(id string) bool {
	if len(id) != 22 {
		return false
	}
	for i, c := range id {
		switch {
		case i == 8 || i == 15:
			if c != '-' {
				return false
			}
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}
