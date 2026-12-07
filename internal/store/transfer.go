package store

import (
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"

	"github.com/darchambault/workfarm/internal/wfpb"
)

// ChunkSize is the uncompressed size of one BlobChunk.
const ChunkSize = 1 << 20

var (
	encoder, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	decoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(4*ChunkSize))
)

// SendBlob streams the blob h as chunks through send.
func (s Store) SendBlob(h string, send func(*wfpb.BlobChunk) error) error {
	f, err := s.Open(h)
	if err != nil {
		return err
	}
	defer f.Close()
	return SendReader(h, f, send)
}

// SendReader streams r, whose content should hash to h, as chunks through
// send. Each chunk is compressed on its own, and sent raw when compression
// does not help. An empty blob is a single empty chunk.
func SendReader(h string, r io.Reader, send func(*wfpb.BlobChunk) error) error {
	cur := make([]byte, ChunkSize)
	next := make([]byte, ChunkSize)
	n, err := io.ReadFull(r, cur)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return err
	}
	for {
		m := 0
		if n == ChunkSize {
			m, err = io.ReadFull(r, next)
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return err
			}
		}
		c := &wfpb.BlobChunk{Hash: h, Last: m == 0}
		if z := encoder.EncodeAll(cur[:n], nil); len(z) < n {
			c.Data, c.Zstd = z, true
		} else {
			c.Data = append([]byte(nil), cur[:n]...)
		}
		if err := send(c); err != nil {
			return err
		}
		if m == 0 {
			return nil
		}
		cur, next, n = next, cur, m
	}
}

// Receiver writes a stream of chunks into the store, one blob at a time.
type Receiver struct {
	s   Store
	cur *Writer
	h   string
	// Stored counts the blobs committed.
	Stored int
}

// NewReceiver starts receiving into s.
func (s Store) NewReceiver() *Receiver { return &Receiver{s: s} }

// Add takes the next chunk. A blob whose content fails its hash is dropped
// and reported, so the sender can resend it.
func (r *Receiver) Add(c *wfpb.BlobChunk) error {
	if r.cur != nil && c.Hash != r.h {
		r.cur.Abort()
		r.cur = nil
		return fmt.Errorf("blob %s ended without its last chunk", short(r.h))
	}
	if r.cur == nil {
		w, err := r.s.Create(c.Hash)
		if err != nil {
			return err
		}
		r.cur, r.h = w, c.Hash
	}
	data := c.Data
	if c.Zstd {
		var err error
		data, err = decoder.DecodeAll(c.Data, nil)
		if err != nil {
			r.cur.Abort()
			r.cur = nil
			return fmt.Errorf("blob %s: %w", short(c.Hash), err)
		}
	}
	if _, err := r.cur.Write(data); err != nil {
		r.cur.Abort()
		r.cur = nil
		return err
	}
	if c.Last {
		w := r.cur
		r.cur = nil
		if err := w.Commit(); err != nil {
			return err
		}
		r.Stored++
	}
	return nil
}

// Close discards a blob left incomplete by a broken stream.
func (r *Receiver) Close() {
	if r.cur != nil {
		r.cur.Abort()
		r.cur = nil
	}
}

func short(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}
