package dispatch

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	"github.com/darchambault/workfarm/internal/fsutil"
	_ "modernc.org/sqlite"
)

// store keeps jobs and runners in SQLite. Only the dispatcher process opens
// it. synchronous=FULL, because a lock forgotten in a power cut could be
// given out twice.
type store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS jobs (
  id     TEXT PRIMARY KEY,
  seq    INTEGER NOT NULL UNIQUE,
  live   INTEGER NOT NULL,
  ended  INTEGER NOT NULL DEFAULT 0, -- unix milliseconds
  record TEXT NOT NULL               -- the Job as JSON
);
CREATE INDEX IF NOT EXISTS jobs_live ON jobs (live, ended);
CREATE TABLE IF NOT EXISTS runners (
  name   TEXT PRIMARY KEY,
  paused INTEGER NOT NULL,
  specs  TEXT NOT NULL -- the Specs as JSON
);
CREATE TABLE IF NOT EXISTS changes (
  id      INTEGER PRIMARY KEY,
  at      INTEGER NOT NULL, -- unix milliseconds
  source  TEXT NOT NULL,
  action  TEXT NOT NULL,
  target  TEXT NOT NULL,
  detail  TEXT NOT NULL
);`

func openStore(path string) (*store, error) {
	if err := fsutil.PrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Opaque: (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath()}
	db, err := sql.Open("sqlite", u.String()+
		"?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=secure_delete(ON)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	return &store{db}, nil
}

func (s *store) close() error { return s.db.Close() }

func (s *store) load() (jobs map[string]*Job, runners map[string]*Runner, seq int64, err error) {
	jobs, runners = map[string]*Job{}, map[string]*Runner{}
	list, err := s.query(`SELECT record FROM jobs WHERE live = 1`)
	if err != nil {
		return nil, nil, 0, err
	}
	for i := range list {
		jobs[list[i].ID] = &list[i]
	}
	if err := s.db.QueryRow(`SELECT IFNULL(MAX(seq), 0) FROM jobs`).Scan(&seq); err != nil {
		return nil, nil, 0, err
	}
	rows, err := s.db.Query(`SELECT name, paused, specs FROM runners`)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var r Runner
		var specs string
		if err := rows.Scan(&r.Name, &r.Paused, &specs); err != nil {
			return nil, nil, 0, err
		}
		if err := json.Unmarshal([]byte(specs), &r.Specs); err != nil {
			return nil, nil, 0, fmt.Errorf("the saved specs of %s are unreadable: %w", r.Name, err)
		}
		runners[r.Name] = &r
	}
	return jobs, runners, seq, rows.Err()
}

func (s *store) save(jobs map[string]*Job, runners map[string]*Runner) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	secrets := false
	for _, j := range jobs {
		if j.State.Ended() && j.Spec.Env != nil {
			// It can hold secrets, and is not needed any more.
			clean := *j
			clean.Spec.Env, j, secrets = nil, &clean, true
		}
		rec, err := json.Marshal(j)
		if err != nil {
			return err
		}
		var ended int64
		if j.State.Ended() {
			ended = j.Ended.UnixMilli()
		}
		if _, err := tx.Exec(`INSERT INTO jobs (id, seq, live, ended, record) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET live = excluded.live, ended = excluded.ended, record = excluded.record`,
			j.ID, j.Seq, !j.State.Ended(), ended, string(rec)); err != nil {
			return err
		}
	}
	for _, r := range runners {
		specs, err := json.Marshal(r.Specs)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO runners (name, paused, specs) VALUES (?, ?, ?)
			ON CONFLICT (name) DO UPDATE SET paused = excluded.paused, specs = excluded.specs`,
			r.Name, r.Paused, string(specs)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil || !secrets {
		return err
	}
	// The log still has the earlier record. If this fails, a later one or the
	// end of the dispatcher does it.
	s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return nil
}

func (s *store) job(id string) (Job, error) {
	list, err := s.query(`SELECT record FROM jobs WHERE id = ?`, id)
	if err != nil {
		return Job{}, err
	}
	if len(list) == 0 {
		return Job{}, fmt.Errorf("%w: %s", ErrNoJob, id)
	}
	return list[0], nil
}

func (s *store) history(limit int) ([]Job, error) {
	return s.query(`SELECT record FROM jobs WHERE live = 0 ORDER BY ended DESC, seq DESC LIMIT ?`, limit)
}

func (s *store) query(q string, args ...any) ([]Job, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		var rec string
		var j Job
		if err := rows.Scan(&rec); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(rec), &j); err != nil {
			return nil, fmt.Errorf("a saved job is unreadable: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *store) note(c Change) error {
	_, err := s.db.Exec(`INSERT INTO changes (at, source, action, target, detail) VALUES (?, ?, ?, ?, ?)`,
		c.At.UnixMilli(), c.From, c.Action, c.Target, c.Detail)
	return err
}

func (s *store) changes(limit int) ([]Change, error) {
	rows, err := s.db.Query(`SELECT at, source, action, target, detail FROM changes ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Change{}
	for rows.Next() {
		var c Change
		var at int64
		if err := rows.Scan(&at, &c.From, &c.Action, &c.Target, &c.Detail); err != nil {
			return nil, err
		}
		c.At = time.UnixMilli(at).UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}
