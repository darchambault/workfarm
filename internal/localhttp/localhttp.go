// Package localhttp lets workfarm's programs on one machine talk to each
// other: a server on a loopback port, found and entered through a file only
// the user can read.
package localhttp

import (
	"bytes"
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
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/darchambault/workfarm/internal/fsutil"
)

// ErrNotRunning means that no server answers for the folder.
var ErrNotRunning = errors.New("not running")

// ErrRunning means that the folder's server runs already.
var ErrRunning = errors.New("already running")

const shutdownPath = "/shutdown"

type endpoint struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

func endpointFile(dir string) string { return filepath.Join(dir, "endpoint.json") }

// Listener is a server's place: only one can exist per folder.
type Listener struct {
	net.Listener
	Token  string
	dir    string
	unlock func()
}

// Listen takes the folder's place and opens a port. Nobody can find it until
// Serve.
//
// port is the one to use if it is free, so that a page in a browser finds the
// server again after a restart; 0 means any.
func Listen(dir string, port int) (*Listener, error) {
	if err := fsutil.PrivateDir(dir); err != nil {
		return nil, err
	}
	unlock, ok, err := fsutil.TryLock(filepath.Join(dir, "lock"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrRunning
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil && port != 0 {
		l, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		unlock()
		return nil, err
	}
	var b [32]byte
	rand.Read(b[:])
	return &Listener{Listener: l, Token: hex.EncodeToString(b[:]), dir: dir, unlock: unlock}, nil
}

// Close gives the place up.
func (l *Listener) Close() error {
	err := l.Listener.Close()
	l.unlock()
	return err
}

// Serve publishes the address and serves h until ctx ends.
func (l *Listener) Serve(ctx context.Context, h http.Handler) error {
	defer l.Close()
	data, err := json.Marshal(endpoint{Addr: l.Addr().String(), Token: l.Token, PID: os.Getpid()})
	if err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(endpointFile(l.dir), data, 0o600); err != nil {
		return err
	}
	defer os.Remove(endpointFile(l.dir))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	inner := h
	h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == shutdownPath &&
			subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+l.Token)) == 1 {
			io.WriteString(w, "{}")
			time.AfterFunc(100*time.Millisecond, cancel) // after the answer
			return
		}
		inner.ServeHTTP(w, r)
	})
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	stop := context.AfterFunc(ctx, func() { srv.Close() })
	defer stop()
	if err := srv.Serve(l.Listener); ctx.Err() == nil {
		return err
	}
	return nil
}

// Client calls the server of a folder. It reads the address anew for every
// call, so it outlives a restart of the server.
type Client struct{ Dir string }

// Shutdown asks the server to end, and waits until it has.
func (c Client) Shutdown(ctx context.Context) error {
	if err := c.Call(ctx, http.MethodPost, shutdownPath, nil, nil); err != nil {
		return err
	}
	for {
		unlock, ok, err := fsutil.TryLock(filepath.Join(c.Dir, "lock"))
		if ok {
			unlock()
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// URL is where the server answers.
func (c Client) URL() (string, error) {
	var ep endpoint
	if err := fsutil.ReadJSON(endpointFile(c.Dir), &ep); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "", err
		}
		return "", ErrNotRunning
	}
	return "http://" + ep.Addr, nil
}

var transport = &http.Transport{Proxy: nil, IdleConnTimeout: 30 * time.Second}

// Error is a refusal by the server.
type Error struct {
	Code    int
	Message string
}

func (e *Error) Error() string { return e.Message }

// Call sends in as JSON, unless it is nil, and reads the answer into out,
// unless that is nil. It returns ErrNotRunning when nobody answers.
func (c Client) Call(ctx context.Context, method, path string, in, out any) error {
	var ep endpoint
	if err := fsutil.ReadJSON(endpointFile(c.Dir), &ep); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotRunning
		}
		return err
	}
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+ep.Addr+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w (%v)", ErrNotRunning, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		// The port belongs to another program by now.
		return ErrNotRunning
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &Error{Code: resp.StatusCode, Message: strings.TrimSpace(string(msg))}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
