// Copyright (C) 2021 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcwire

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"

	"github.com/zeebo/assert"
)

func TestWriter(t *testing.T) {
	run := func(size int) func(t *testing.T) {
		return func(t *testing.T) {
			var exp []byte
			var got bytes.Buffer

			wr := NewWriter(&got, size)
			for range 1000 {
				fr := RandFrame()
				exp = AppendFrame(exp, fr)
				assert.NoError(t, wr.WriteFrame(fr))
			}
			assert.NoError(t, wr.Flush())
			assert.That(t, bytes.Equal(exp, got.Bytes()))
		}
	}

	t.Run("Size 0B", run(0))
	t.Run("Size 1B", run(1))
	t.Run("Size 64B", run(64))
	t.Run("Size 1MB", run(1024*1024))
}

type partialWriter struct{ bytes.Buffer }

func (w *partialWriter) Write(p []byte) (int, error) {
	if w.Len() == 0 {
		w.Buffer.Write(p[:len(p)/2])
		return len(p) / 2, errors.New("partial")
	}
	return w.Buffer.Write(p)
}

// TestWriter_StickyError checks that nothing is written after a failed write,
// which could have left a partial frame that later bytes would complete.
func TestWriter_StickyError(t *testing.T) {
	var got partialWriter
	wr := NewWriter(&got, 0)

	assert.NoError(t, wr.WriteFrame(RandFrame()))
	assert.Error(t, wr.Flush())
	n := got.Len()

	assert.Error(t, wr.WriteFrame(RandFrame()))
	assert.Error(t, wr.Flush())
	assert.Equal(t, got.Len(), n)
}

// TestWriter_StickyErrorFull checks that the error from a write triggered by
// the buffer filling up is sticky too.
func TestWriter_StickyErrorFull(t *testing.T) {
	var got partialWriter
	wr := NewWriter(&got, 1)

	assert.Error(t, wr.WriteFrame(RandFrame()))
	n := got.Len()

	assert.Error(t, wr.WriteFrame(RandFrame()))
	assert.Error(t, wr.Flush())
	assert.Equal(t, got.Len(), n)
}

type buffersWriter struct {
	bytes.Buffer
	calls int
}

func (w *buffersWriter) WriteBuffers(bufs *net.Buffers) (int64, error) {
	w.calls++
	return bufs.WriteTo(&w.Buffer)
}

func TestWriter_BuffersWriter(t *testing.T) {
	var exp []byte
	got := new(buffersWriter)

	wr := NewWriterWithBuffers(got, 64)
	for range 100 {
		fr := RandFrame()
		exp = AppendFrame(exp, fr)
		assert.NoError(t, wr.WriteFrame(fr))
	}
	assert.NoError(t, wr.Flush())
	assert.Equal(t, got.Bytes(), exp)
	assert.That(t, got.calls > 0)
}

type shortWriter struct{ buffersWriter }

func (w *shortWriter) Write(p []byte) (int, error) {
	return w.Buffer.Write(p[:len(p)-1])
}

func TestWriter_ShortWrite(t *testing.T) {
	fr := Frame{ID: ID{Stream: 1, Message: 1}, Kind: KindMessage, Data: []byte("a"), Done: true}

	// A promoted WriteBuffers must not bypass the wrapper's Write.
	got := new(shortWriter)
	wr := NewWriter(got, 1)
	assert.That(t, errors.Is(wr.WriteFrame(fr), io.ErrShortWrite))
	assert.Equal(t, got.calls, 0)
	assert.That(t, errors.Is(wr.Flush(), io.ErrShortWrite))

	wr = NewWriter(new(shortWriter), 0)
	assert.NoError(t, wr.WriteFrame(fr))
	assert.That(t, errors.Is(wr.Flush(), io.ErrShortWrite))
	assert.That(t, errors.Is(wr.WriteFrame(fr), io.ErrShortWrite))
}

type shortBuffersWriter struct{ bytes.Buffer }

func (w *shortBuffersWriter) WriteBuffers(bufs *net.Buffers) (int64, error) {
	n, err := bufs.WriteTo(&w.Buffer)
	return n - 1, err
}

// After a short write the peer could mistake the next frame for the missing
// bytes. Further writes must fail.
func TestWriter_ShortBuffersWrite(t *testing.T) {
	wr := NewWriterWithBuffers(new(shortBuffersWriter), 64)
	fr := Frame{ID: ID{Stream: 1, Message: 1}, Kind: KindMessage, Data: make([]byte, 128), Done: true}

	assert.That(t, errors.Is(wr.WriteFrame(fr), io.ErrShortWrite))
	assert.That(t, errors.Is(wr.WriteFrame(fr), io.ErrShortWrite))
	assert.That(t, errors.Is(wr.Flush(), io.ErrShortWrite))
}

type countingWriter struct {
	bytes.Buffer
	writes int
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.Buffer.Write(p)
}

// A separate header write could cost an extra TLS record.
func TestWriter_LargeFrameOneWrite(t *testing.T) {
	got := new(countingWriter)
	wr := NewWriter(got, 64)
	fr := Frame{ID: ID{Stream: 1, Message: 1}, Kind: KindMessage, Data: make([]byte, 128), Done: true}

	assert.NoError(t, wr.WriteFrame(fr))
	assert.Equal(t, got.writes, 1)
	assert.Equal(t, got.Bytes(), AppendFrame(nil, fr))
}

type blockingBuffersWriter struct{ started, release chan struct{} }

func (w *blockingBuffersWriter) Write(p []byte) (int, error) { return len(p), nil }

func (w *blockingBuffersWriter) WriteBuffers(bufs *net.Buffers) (int64, error) {
	close(w.started)
	<-w.release
	return bufs.WriteTo(io.Discard)
}

// Empty must stay false until the vector write completes.
func TestWriter_EmptyDuringBuffersWrite(t *testing.T) {
	w := &blockingBuffersWriter{started: make(chan struct{}), release: make(chan struct{})}
	wr := NewWriterWithBuffers(w, 64)
	fr := Frame{ID: ID{Stream: 1, Message: 1}, Kind: KindMessage, Data: make([]byte, 128), Done: true}

	errc := make(chan error, 1)
	go func() { errc <- wr.WriteFrame(fr) }()
	<-w.started
	assert.That(t, !wr.Empty())
	close(w.release)
	assert.NoError(t, <-errc)
	assert.That(t, wr.Empty())
}
