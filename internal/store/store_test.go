package store

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/darchambault/workfarm/internal/wfpb"
)

func hashOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func roundTrip(t *testing.T, data []byte) {
	t.Helper()
	src := Store{Dir: t.TempDir()}
	dst := Store{Dir: t.TempDir()}
	h := hashOf(data)
	var chunks []*wfpb.BlobChunk
	if err := SendReader(h, bytes.NewReader(data), func(c *wfpb.BlobChunk) error { chunks = append(chunks, c); return nil }); err != nil {
		t.Fatal(err)
	}
	if !chunks[len(chunks)-1].Last {
		t.Fatal("last chunk not marked")
	}
	for _, c := range chunks[:len(chunks)-1] {
		if c.Last {
			t.Fatal("early last chunk")
		}
	}
	r := dst.NewReceiver()
	for _, c := range chunks {
		if err := r.Add(c); err != nil {
			t.Fatal(err)
		}
	}
	if r.Stored != 1 || !dst.Has(h) {
		t.Fatalf("blob not stored (stored=%d)", r.Stored)
	}
	_ = src
}

func TestRoundTripSizes(t *testing.T) {
	random := make([]byte, 2*ChunkSize+17)
	rand.Read(random)
	for name, data := range map[string][]byte{
		"empty":            {},
		"small":            []byte("hello"),
		"exactly 1 chunk":  bytes.Repeat([]byte("a"), ChunkSize),
		"exactly 2 chunks": bytes.Repeat([]byte("b"), 2*ChunkSize),
		"random":           random,
	} {
		t.Run(name, func(t *testing.T) { roundTrip(t, data) })
	}
}

func TestCorruptBlobIsDropped(t *testing.T) {
	dst := Store{Dir: t.TempDir()}
	h := hashOf([]byte("good"))
	r := dst.NewReceiver()
	err := r.Add(&wfpb.BlobChunk{Hash: h, Data: []byte("evil"), Last: true})
	if !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("want ErrHashMismatch, got %v", err)
	}
	if dst.Has(h) {
		t.Fatal("corrupt blob was stored")
	}
	// The receiver keeps working for the next blob.
	if err := r.Add(&wfpb.BlobChunk{Hash: h, Data: []byte("good"), Last: true}); err != nil {
		t.Fatal(err)
	}
	if !dst.Has(h) {
		t.Fatal("resent blob not stored")
	}
}

func TestInvalidHashRefused(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	for _, h := range []string{"", "../../etc/passwd", "ABCDEF" + hashOf(nil)[6:]} {
		if _, err := s.Create(h); err == nil {
			t.Errorf("Create(%q) accepted", h)
		}
		if s.Has(h) {
			t.Errorf("Has(%q)", h)
		}
	}
}
