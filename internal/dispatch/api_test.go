package dispatch

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testToken = "0123456789abcdef0123456789abcdef"

type client struct {
	t     *testing.T
	base  string
	http  *http.Client
	token string
}

func serve(t *testing.T, f *farm) (*API, *client) {
	t.Helper()
	a, err := NewAPI(f.Dispatcher, testToken)
	f.ok(err)
	s := httptest.NewServer(a)
	t.Cleanup(s.Close)
	return a, &client{t: t, base: s.URL, http: &http.Client{Timeout: 10 * time.Second}, token: testToken}
}

func (c *client) do(method, path, body string, edit func(*http.Request)) (int, string) {
	c.t.Helper()
	r, err := http.NewRequest(method, c.base+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	if c.token != "" {
		r.Header.Set("Authorization", "Bearer "+c.token)
	}
	if edit != nil {
		edit(r)
	}
	res, err := c.http.Do(r)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func (c *client) want(code int, method, path, body string) string {
	c.t.Helper()
	got, out := c.do(method, path, body, nil)
	if got != code {
		c.t.Fatalf("%s %s: %d %s, want %d", method, path, got, out, code)
	}
	return out
}

// browser opens the dashboard the way `workfarm ui` does.
func (c *client) browser() (*client, string) {
	c.t.Helper()
	var k struct{ Key string }
	if err := json.Unmarshal([]byte(c.want(200, "POST", "/api/key", "")), &k); err != nil {
		c.t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	b := &client{t: c.t, base: c.base, http: &http.Client{Jar: jar, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	b.want(303, "GET", "/open?key="+k.Key, "")
	return b, k.Key
}

func TestAPIActions(t *testing.T) {
	f := newFarm(t, "aurora", "illumia")
	_, c := serve(t, f)
	const gpu = `{"command":["x"],"pin":"illumia","claims":[{"resource":"gpu"}]}`
	c.want(200, "POST", "/api/jobs", gpu)
	var j Job
	if err := json.Unmarshal([]byte(c.want(200, "POST", "/api/jobs", gpu)), &j); err != nil {
		t.Fatal(err)
	}
	b, _ := c.browser()
	b.want(200, "POST", "/api/jobs/"+j.ID+"/priority", `{"priority":1}`)
	b.want(400, "POST", "/api/jobs/"+j.ID+"/priority", `{"priority":9}`)
	b.want(200, "POST", "/api/jobs/"+j.ID+"/pin", `{"runner":"aurora"}`)
	f.want(j.ID, Assigned, "aurora")
	b.want(409, "POST", "/api/jobs/"+j.ID+"/pin", `{"runner":"illumia"}`)
	b.want(404, "POST", "/api/jobs/nope/cancel", "")
	b.want(400, "POST", "/api/jobs/"+j.ID+"/rerun", "")
	f.report(j.ID, Finished)
	b.want(200, "POST", "/api/jobs/"+j.ID+"/rerun", "")
	c.want(200, "POST", "/api/runners/aurora/pause", `{"paused":true}`)

	var cs []Change
	if err := json.Unmarshal([]byte(b.want(200, "GET", "/api/changes", "")), &cs); err != nil {
		t.Fatal(err)
	}
	if len(cs) != 4 || cs[0].Action != "pause" || cs[0].From != FromCommand || cs[2].Action != "pin" || cs[2].From != FromDashboard {
		t.Fatalf("changes: %+v", cs)
	}
	var s Snapshot
	if err := json.Unmarshal([]byte(b.want(200, "GET", "/api/state", "")), &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Runners) != 2 || !s.Runners[0].Paused || len(s.Jobs) != 2 {
		t.Fatalf("state: %+v", s)
	}
}

func TestAPIAccess(t *testing.T) {
	f := newFarm(t, "aurora")
	a, c := serve(t, f)
	b, used := c.browser()
	stranger := &client{t: t, base: c.base, http: c.http}
	stranger.want(401, "GET", "/api/state", "")
	stranger.want(401, "GET", "/open?key="+used, "") // a key works once
	stranger.want(401, "GET", "/open?key=", "")
	b.want(403, "POST", "/api/jobs", `{"command":["x"]}`) // the page cannot start commands
	b.want(403, "POST", "/api/key", "")
	b.want(200, "GET", "/api/state", "")
	for name, edit := range map[string]func(*http.Request){
		"another site":    func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"another port":    func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:1") },
		"a rebound name":  func(r *http.Request) { r.Host = "evil.example" },
		"an opaque frame": func(r *http.Request) { r.Header.Set("Origin", "null") },
	} {
		if code, _ := b.do("GET", "/api/state", "", edit); code != 403 {
			t.Errorf("%s got %d", name, code)
		}
	}
	a.mu.Lock()
	a.now = func() time.Time { return time.Now().Add(sessionLife + time.Minute) }
	a.mu.Unlock()
	b.want(401, "GET", "/api/state", "")
	if _, err := NewAPI(f.Dispatcher, ""); err == nil {
		t.Error("an empty token was accepted")
	}
}

func TestAPIEvents(t *testing.T) {
	f := newFarm(t, "aurora")
	_, c := serve(t, f)
	r, _ := http.NewRequest("GET", c.base+"/api/events", nil)
	r.Header.Set("Authorization", "Bearer "+testToken)
	res, err := c.http.Do(r)
	f.ok(err)
	defer res.Body.Close()
	in := bufio.NewScanner(res.Body)
	next := func() (s Snapshot) {
		for in.Scan() {
			if data, ok := strings.CutPrefix(in.Text(), "data: "); ok {
				f.ok(json.Unmarshal([]byte(data), &s))
				return s
			}
		}
		t.Fatal("the stream ended")
		return s
	}
	if s := next(); len(s.Jobs) != 0 {
		t.Fatalf("first event: %+v", s)
	}
	f.submit(Spec{}, "gpu")
	if s := next(); len(s.Jobs) != 1 || s.Jobs[0].Runner != "aurora" {
		t.Fatalf("second event: %+v", s)
	}
}

func TestDashboardPage(t *testing.T) {
	f := newFarm(t, "aurora")
	a, c := serve(t, f)
	a.Log = func(_ context.Context, j Job, w io.Writer) error {
		_, err := io.WriteString(w, "output of "+j.ID)
		return err
	}
	b, _ := c.browser()
	stranger := &client{t: t, base: c.base, http: c.http}
	for _, p := range []string{"/", "/app.js", "/app.css"} {
		stranger.want(401, "GET", p, "")
		b.want(200, "GET", p, "")
	}
	res, err := b.http.Get(c.base + "/")
	f.ok(err)
	res.Body.Close()
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("policy: %q", csp)
	}
	id := f.submit(Spec{}, "gpu")
	waiting := f.submit(Spec{}, "gpu")
	stranger.want(401, "GET", "/api/jobs/"+id+"/log", "")
	if out := b.want(200, "GET", "/api/jobs/"+id+"/log", ""); out != "output of "+id {
		t.Errorf("log: %q", out)
	}
	b.want(400, "GET", "/api/jobs/"+waiting+"/log", "")
}
