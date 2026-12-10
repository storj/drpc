// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcwire

import (
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"

	"storj.io/drpc/drpcdebug"
)

//
// Writer
//

// BuffersWriter can write a frame header and payload in one call.
// WriteBuffers may advance or replace the slice descriptors in bufs.
// It must leave the bytes unchanged and retain no references after returning.
// It exists for drpcmanager and may change.
type BuffersWriter interface {
	io.Writer
	WriteBuffers(bufs *net.Buffers) (int64, error)
}

// Writer is a helper to buffer and write packets and frames to an io.Writer.
type Writer struct {
	empty atomic.Uint32
	w     io.Writer
	bw    BuffersWriter
	size  int
	mu    sync.Mutex
	buf   []byte
	vec   [2][]byte
	bufs  net.Buffers
	err   error // sticky: a failed write may have left a partial frame on w
}

// NewWriter returns a Writer that will attempt to buffer size data before
// sending it to the io.Writer.
func NewWriter(w io.Writer, size int) *Writer {
	if size <= 0 {
		size = 4 * 1024
	}

	return &Writer{
		w:    w,
		size: size,
		buf:  make([]byte, 0, size),
	}
}

// NewWriterWithBuffers is like NewWriter but uses WriteBuffers for large frames.
// It exists for drpcmanager and may change.
func NewWriterWithBuffers(w BuffersWriter, size int) *Writer {
	b := NewWriter(w, size)
	b.bw = w
	return b
}

func (b *Writer) log(what string, cb func() string) {
	if drpcdebug.Enabled {
		drpcdebug.Log(func() (_, _, _ string) { return fmt.Sprintf("<wri %p>", b), what, cb() })
	}
}

// WritePacket writes the packet as a single frame, ignoring any size
// constraints.
func (b *Writer) WritePacket(pkt Packet) (err error) {
	return b.WriteFrame(Frame{
		Data:    pkt.Data,
		ID:      pkt.ID,
		Kind:    pkt.Kind,
		Control: pkt.Control,
		Done:    true,
	})
}

// Empty returns true if there are no bytes buffered in the writer.
func (b *Writer) Empty() bool {
	return b.empty.Load() == 0
}

// Reset clears any pending data in the buffer.
func (b *Writer) Reset() *Writer {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.buf = b.buf[:0]
	b.empty.Store(0)
	return b
}

func (b *Writer) writeLocked(p []byte) {
	var n int
	n, b.err = b.w.Write(p)
	if b.err == nil && n != len(p) {
		b.err = io.ErrShortWrite
	}
}

// WriteFrame buffers a frame and flushes when the buffer reaches its
// configured size. With NewWriterWithBuffers, payloads at least that large
// go directly to the underlying writer.
func (b *Writer) WriteFrame(fr Frame) (err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.err != nil {
		return b.err
	}
	// A separate header write can cost an extra TLS record. Skip the copy
	// only when we can send both parts in one call.
	if b.bw != nil && len(fr.Data) >= b.size {
		if len(b.buf) == 0 {
			b.empty.Store(1)
		}
		b.buf = appendFrameHeader(b.buf, fr)
		b.vec = [2][]byte{b.buf, fr.Data}
		b.bufs = b.vec[:]
		var n int64
		n, b.err = b.bw.WriteBuffers(&b.bufs)
		if b.err == nil && n != int64(len(b.buf)+len(fr.Data)) {
			b.err = io.ErrShortWrite
		}
		b.vec, b.bufs = [2][]byte{}, nil
		b.buf = b.buf[:0]
		b.empty.Store(0)
		return b.err
	}
	if len(b.buf) == 0 {
		b.empty.Store(1)
	}
	b.buf = AppendFrame(b.buf, fr)
	if len(b.buf) >= b.size {
		b.log("FLUSH", func() string { return fmt.Sprintf("buffer: %d > %d", len(b.buf), b.size) })
		b.writeLocked(b.buf)
		b.buf = b.buf[:0]
		b.empty.Store(0)
	}
	return b.err
}

// Flush forces a flush of any buffered data to the io.Writer. It is a no-op if
// there is no data in the buffer. Once a write to the io.Writer fails, every
// later WriteFrame and Flush returns that error, because the failed write may
// have left a partial frame that would corrupt anything written after it.
func (b *Writer) Flush() (err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.err != nil {
		return b.err
	}
	if len(b.buf) > 0 {
		b.writeLocked(b.buf)
		b.log("FLUSH", func() string { return fmt.Sprintf("explicit: %d", len(b.buf)) })
		b.buf = b.buf[:0]
		b.empty.Store(0)
	}
	return b.err
}
