package dispatch

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// API is the dispatcher's local HTTP interface, shared by the commands and
// the dashboard. Serve it on a loopback address only.
//
// A command authenticates with the token, which it reads from a file only the
// user can read. A browser gets in with a one-time key the command asked for,
// traded for a session cookie. Any website open in the user's browser can
// send requests to a loopback port, so the Host and Origin headers are
// checked too, and a browser session can never submit a new command.
type API struct {
	d     *Dispatcher
	token string
	mux   *http.ServeMux
	now   func() time.Time
	// Prepare, if set, completes a submitted Spec, or refuses it.
	Prepare func(Spec) (Spec, error)
	// Log, if set, copies a job's output to w, following it until the job ends.
	Log func(ctx context.Context, j Job, w io.Writer) error

	mu       sync.Mutex
	keys     map[string]time.Time // one-time keys and when they expire
	sessions map[string]time.Time
	alive    map[string]time.Time // tied jobs and when their submitter was last heard
	swept    time.Time
}

const (
	keyLife       = time.Minute
	sessionLife   = 12 * time.Hour
	sessionCookie = "workfarm_session"
	maxBody       = 1 << 20
)

// Who made a change, as the change log records it.
const (
	FromCommand   = "command"
	FromDashboard = "dashboard"
	FromItself    = "dispatcher"
)

type source struct {
	http.ResponseWriter
	from string
}

// NewAPI serves d to whoever has token, which must not be empty.
func NewAPI(d *Dispatcher, token string) (*API, error) {
	if len(token) < 32 {
		return nil, errors.New("the API token is too short")
	}
	a := &API{d: d, token: token, mux: http.NewServeMux(), now: time.Now,
		keys: map[string]time.Time{}, sessions: map[string]time.Time{}, alive: map[string]time.Time{}}
	a.mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) { reply(w, a.state()) })
	a.mux.HandleFunc("GET /api/events", a.events)
	a.mux.HandleFunc("GET /api/history", func(w http.ResponseWriter, r *http.Request) {
		jobs, err := d.History(limit(r))
		for i := range jobs {
			jobs[i] = public(jobs[i])
		}
		answer(w, jobs, err)
	})
	a.mux.HandleFunc("GET /api/changes", func(w http.ResponseWriter, r *http.Request) {
		cs, err := d.Changes(limit(r))
		answer(w, cs, err)
	})
	a.mux.HandleFunc("GET /api/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		j, err := d.Job(r.PathValue("id"))
		answer(w, public(j), err)
	})
	a.mux.HandleFunc("GET /api/jobs/{id}/log", a.log)
	a.mux.Handle("GET /", http.FileServerFS(page))
	a.mux.HandleFunc("POST /api/jobs", a.submit)
	a.mux.HandleFunc("POST /api/jobs/{id}/rerun", a.rerun)
	a.mux.HandleFunc("POST /api/jobs/{id}/cancel", a.act("cancel", func(id string, _ body) (string, error) {
		return "", d.Cancel(id)
	}))
	a.mux.HandleFunc("POST /api/jobs/{id}/priority", a.act("priority", func(id string, b body) (string, error) {
		return strconv.Itoa(b.Priority), d.SetPriority(id, b.Priority)
	}))
	a.mux.HandleFunc("POST /api/jobs/{id}/pin", a.act("pin", func(id string, b body) (string, error) {
		return b.Runner, d.Pin(id, b.Runner)
	}))
	a.mux.HandleFunc("POST /api/runners/{id}/pause", a.act("pause", func(name string, b body) (string, error) {
		return strconv.FormatBool(b.Paused), d.Pause(name, b.Paused)
	}))
	a.mux.HandleFunc("POST /api/key", a.newKey)
	a.mux.HandleFunc("POST /api/jobs/{id}/alive", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.alive[r.PathValue("id")] = a.now()
		a.mu.Unlock()
		reply(w, map[string]bool{"ok": true})
	})
	return a, nil
}

// ServeHTTP checks who is asking before anything else happens.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !loopbackHost(r.Host) || !sameOrigin(r) {
		http.Error(w, "refused", http.StatusForbidden)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; "+
		"img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	if r.Method == http.MethodGet && r.URL.Path == "/open" {
		a.open(w, r)
		return
	}
	from := a.who(r)
	if from == "" {
		http.Error(w, "open the dashboard with `workfarm ui`", http.StatusUnauthorized)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	a.mux.ServeHTTP(source{w, from}, r)
}

// Flush lets the event stream through the wrapper.
func (s source) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func from(w http.ResponseWriter) string {
	s, _ := w.(source)
	return s.from
}

// loopbackHost guards against a website whose name was pointed at 127.0.0.1.
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "[::1]"
}

func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && u.Scheme == "http" && u.Host == r.Host
}

func (a *API) who(r *http.Request) string {
	want := "Bearer " + a.token
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) == 1 {
		return FromCommand
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if until, ok := a.sessions[c.Value]; ok && a.now().Before(until) {
		return FromDashboard
	}
	return ""
}

func (a *API) newKey(w http.ResponseWriter, r *http.Request) {
	if from(w) != FromCommand {
		http.Error(w, "only a command can ask for a key", http.StatusForbidden)
		return
	}
	k := secret()
	a.mu.Lock()
	expire(a.keys, a.now())
	a.keys[k] = a.now().Add(keyLife)
	a.mu.Unlock()
	reply(w, map[string]string{"key": k})
}

// open trades a one-time key for a session.
func (a *API) open(w http.ResponseWriter, r *http.Request) {
	k := r.URL.Query().Get("key")
	a.mu.Lock()
	until, ok := a.keys[k]
	delete(a.keys, k)
	ok = ok && a.now().Before(until)
	s := secret()
	if ok {
		expire(a.sessions, a.now())
		a.sessions[s] = a.now().Add(sessionLife)
	}
	a.mu.Unlock()
	if !ok {
		http.Error(w, "this link was already used or has expired: run `workfarm ui` again", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: s, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: int(sessionLife.Seconds())})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func expire(m map[string]time.Time, now time.Time) {
	for k, until := range m {
		if !now.Before(until) {
			delete(m, k)
		}
	}
}

func secret() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// public is a job without the submitter's environment.
func public(j Job) Job {
	j.Spec.Env = nil
	return j
}

func (a *API) state() Snapshot {
	s := a.d.Snapshot()
	for i := range s.Jobs {
		s.Jobs[i] = public(s.Jobs[i])
	}
	return s
}

func (a *API) submit(w http.ResponseWriter, r *http.Request) {
	if from(w) != FromCommand {
		http.Error(w, "the dashboard cannot submit new commands", http.StatusForbidden)
		return
	}
	var s Spec
	if !read(w, r, &s) {
		return
	}
	if a.Prepare != nil {
		var err error
		if s, err = a.Prepare(s); err != nil {
			answer(w, nil, err)
			return
		}
	}
	j, err := a.d.Submit(s)
	answer(w, public(j), err)
}

// rerun submits an ended job again, as it was.
func (a *API) rerun(w http.ResponseWriter, r *http.Request) {
	old, err := a.d.Job(r.PathValue("id"))
	if err == nil && !old.State.Ended() {
		err = errors.New("the job has not ended")
	}
	if err != nil {
		answer(w, nil, err)
		return
	}
	old.Spec.Tied = false // nobody waits for this one
	j, err := a.d.Submit(old.Spec)
	if err == nil {
		err = a.d.note(from(w), "rerun", old.ID, j.ID)
	}
	answer(w, public(j), err)
}

// Sweep cancels the tied jobs whose submitter has been silent for longer than
// patience. Call it every few seconds.
func (a *API) Sweep(patience time.Duration) error {
	a.mu.Lock()
	now := a.now()
	if now.Sub(a.swept) > patience/2 {
		// The dispatcher just started, or the machine slept: everyone was
		// silent, and gets a new chance.
		clear(a.alive)
	}
	a.swept = now
	var gone []string
	live := map[string]bool{}
	for _, j := range a.d.Snapshot().Jobs {
		if !j.Spec.Tied || j.CancelRequested {
			continue
		}
		live[j.ID] = true
		if at, ok := a.alive[j.ID]; !ok {
			a.alive[j.ID] = now
		} else if now.Sub(at) > patience {
			gone = append(gone, j.ID)
		}
	}
	for id := range a.alive {
		if !live[id] {
			delete(a.alive, id)
		}
	}
	a.mu.Unlock()
	for _, id := range gone {
		if err := a.d.Cancel(id); err != nil && !errors.Is(err, ErrNoJob) {
			return err
		}
		if err := a.d.note(FromItself, "cancel", id, "the command that queued it is gone"); err != nil {
			return err
		}
	}
	return nil
}

type body struct {
	Priority int    `json:"priority"`
	Runner   string `json:"runner"`
	Paused   bool   `json:"paused"`
}

// act runs a manual change and records it.
func (a *API) act(action string, f func(target string, b body) (detail string, err error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var b body
		if !read(w, r, &b) {
			return
		}
		target := r.PathValue("id")
		detail, err := f(target, b)
		if err == nil {
			err = a.d.note(from(w), action, target, detail)
		}
		answer(w, map[string]bool{"ok": true}, err)
	}
}

// events streams the live state: once at the start, then at every change.
func (a *API) events(w http.ResponseWriter, r *http.Request) {
	f, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "cannot stream", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	alive := time.NewTicker(20 * time.Second)
	defer alive.Stop()
	for {
		changed := a.d.Changed()
		data, err := json.Marshal(a.state())
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "event: state\ndata: %s\n\n", data); err != nil {
			return
		}
		f.Flush()
		for waiting := true; waiting; {
			select {
			case <-r.Context().Done():
				return
			case <-changed:
				waiting = false
			case <-alive.C:
				if _, err := io.WriteString(w, ": still here\n\n"); err != nil {
					return
				}
				f.Flush()
			}
		}
	}
}

// log streams a job's output as plain text.
func (a *API) log(w http.ResponseWriter, r *http.Request) {
	j, err := a.d.Job(r.PathValue("id"))
	if err == nil && (a.Log == nil || j.Runner == "") {
		err = errors.New("the job has no output yet")
	}
	if err != nil {
		answer(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fw := flushWriter{w}
	if err := a.Log(r.Context(), j, fw); err != nil && r.Context().Err() == nil {
		fmt.Fprintf(fw, "\n[workfarm] the output stops here: %v\n", err)
	}
}

// flushWriter sends every write at once.
type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

func limit(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n < 1 {
		return 50
	}
	return min(n, 500)
}

func read(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func answer(w http.ResponseWriter, v any, err error) {
	switch {
	case err == nil:
		reply(w, v)
	case errors.Is(err, ErrNoJob), errors.Is(err, ErrNoRunner):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, ErrStarted):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, errSave):
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}
