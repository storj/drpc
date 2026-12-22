// Copyright (C) 2021 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcstream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/zeebo/assert"
	"github.com/zeebo/errs"

	"storj.io/drpc"
	"storj.io/drpc/drpctest"
	"storj.io/drpc/drpcwire"
)

func TestStream_StateTransitions(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	any := errors.New("any sentinel error")

	handlePacket := func(st *Stream, kind drpcwire.Kind) error {
		return st.HandlePacket(drpcwire.Packet{Kind: kind})
	}

	checkErrs := func(t *testing.T, exp interface{}, got error) {
		t.Helper()

		if cl, ok := exp.(*errs.Class); ok {
			assert.That(t, cl.Has(got))
		} else {
			switch exp {
			case any:
				assert.Error(t, got)
			case nil:
				assert.NoError(t, got)
			default:
				assert.Equal(t, exp, got)
			}
		}
	}

	cases := []struct {
		Op   func(st *Stream) error
		Send interface{}
		Recv error
	}{
		{ // send close
			Op:   func(st *Stream) error { return st.Close() },
			Send: any,
			Recv: any,
		},

		{ // send error
			Op:   func(st *Stream) error { return st.SendError(errors.New("test")) },
			Send: io.EOF,
			Recv: any,
		},

		{ // send closesend
			Op:   func(st *Stream) error { return st.CloseSend() },
			Send: any,
			Recv: nil,
		},

		{ // recv cancel
			Op:   func(st *Stream) error { st.Cancel(context.Canceled); return nil },
			Send: io.EOF,
			Recv: context.Canceled,
		},

		{ // recv deadline
			Op:   func(st *Stream) error { st.Cancel(context.DeadlineExceeded); return nil },
			Send: io.EOF,
			Recv: context.DeadlineExceeded,
		},

		{ // recv close
			Op:   func(st *Stream) error { return handlePacket(st, drpcwire.KindClose) },
			Send: &drpc.ClosedError,
			Recv: io.EOF,
		},

		{ // recv error
			Op:   func(st *Stream) error { return handlePacket(st, drpcwire.KindError) },
			Send: io.EOF,
			Recv: any,
		},

		{ // recv closesend
			Op:   func(st *Stream) error { return handlePacket(st, drpcwire.KindCloseSend) },
			Send: nil,
			Recv: io.EOF,
		},
	}

	for _, test := range cases {
		st := New(ctx, 0, drpcwire.NewWriter(io.Discard, 0))
		assert.NoError(t, test.Op(st))

		checkErrs(t, test.Send, st.RawWrite(drpcwire.KindMessage, nil))

		if test.Recv == nil {
			ctx.Run(func(ctx context.Context) { _ = handlePacket(st, drpcwire.KindMessage) })
		}
		_, err := st.RawRecv()
		checkErrs(t, test.Recv, err)
	}
}

func TestStream_Unblocks(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	handlePacket := func(st *Stream, kind drpcwire.Kind) error {
		return st.HandlePacket(drpcwire.Packet{Kind: kind})
	}

	cases := []struct {
		Op func(st *Stream) error
	}{
		{ // send close
			Op: func(st *Stream) error { return st.Close() },
		},

		{ // send error
			Op: func(st *Stream) error { return st.SendError(errors.New("test")) },
		},

		{ // recv cancel
			Op: func(st *Stream) error { st.Cancel(context.Canceled); return nil },
		},

		{ // recv deadline
			Op: func(st *Stream) error { st.Cancel(context.DeadlineExceeded); return nil },
		},

		{ // recv close
			Op: func(st *Stream) error { return handlePacket(st, drpcwire.KindClose) },
		},

		{ // recv error
			Op: func(st *Stream) error { return handlePacket(st, drpcwire.KindError) },
		},

		{ // recv closesend
			Op: func(st *Stream) error { return handlePacket(st, drpcwire.KindCloseSend) },
		},
	}

	for _, test := range cases {
		st := New(ctx, 0, drpcwire.NewWriter(io.Discard, 0))

		ctx.Run(func(ctx context.Context) { _, _ = st.RawRecv() })
		assert.NoError(t, test.Op(st))
		ctx.Wait()
	}
}

func TestStream_ContextCancel(t *testing.T) {
	ctx := t.Context()
	st := New(ctx, 0, drpcwire.NewWriter(io.Discard, 0))

	child, cancel := context.WithCancel(st.Context())
	defer cancel()

	assert.NoError(t, st.Close())
	<-st.Context().Done()
	<-child.Done()
}

func TestStream_ConcurrentCloseCancel(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	defer func() { _ = pw.Close() }()

	st := New(ctx, 0, drpcwire.NewWriter(pw, 0))

	// start the Close call
	errch := make(chan error, 1)
	go func() { errch <- st.Close() }()

	// wait for the close to begin writing
	_, err := pr.Read(make([]byte, 1))
	assert.NoError(t, err)

	// cancel the context and close the transport
	st.Cancel(context.Canceled)
	assert.NoError(t, pw.Close())

	// we should always receive the canceled error
	assert.That(t, errors.Is(<-errch, context.Canceled))
}

func TestStream_Control(t *testing.T) {
	st := New(t.Context(), 0, drpcwire.NewWriter(io.Discard, 0))

	// N.B. the stream will return nil on any HandlePacket calls after the
	// stream has been terminated for any reason, including if an invalid
	// packet has been sent. the order of these two assertions is important!

	// an invalid packet is not an error if the control bit is set
	assert.NoError(t, st.HandlePacket(drpcwire.Packet{Control: true}))

	// an invalid packet is an error if the control bit it not set
	assert.That(t, drpc.InternalError.Has(st.HandlePacket(drpcwire.Packet{})))
}

func TestStream_CorkUntilFirstRead(t *testing.T) {
	run := func() {
		ctx := drpctest.NewTracker(t)
		defer ctx.Close()

		var buf bytes.Buffer
		st := New(ctx, 0, drpcwire.NewWriter(&buf, 50))

		// concurrently read and write at the same time.
		// we should always see the write happen.

		errch := make(chan error, 3)
		ctx.Run(func(ctx context.Context) {
			errch <- st.MsgSend([]byte("write"), byteEncoding{})
		})
		ctx.Run(func(ctx context.Context) {
			_, err := st.RawRecv()
			errch <- err
		})
		ctx.Run(func(ctx context.Context) {
			errch <- st.HandlePacket(drpcwire.Packet{
				Data: []byte("read"),
				ID:   drpcwire.ID{Message: 1},
				Kind: drpcwire.KindMessage,
			})
		})

		assert.NoError(t, <-errch)
		assert.NoError(t, <-errch)
		assert.NoError(t, <-errch)

		assert.Equal(t, buf.String(), "\x05\x00\x01\x05write")
	}
	for range 100 {
		run()
	}
}

type byteEncoding struct{}

func (byteEncoding) Marshal(msg drpc.Message) ([]byte, error) { return msg.([]byte), nil }
func (byteEncoding) Unmarshal(buf []byte, msg drpc.Message) error {
	*msg.(*[]byte) = append(*msg.(*[]byte), buf...)
	return nil
}

func TestStream_PacketBufferReuse(t *testing.T) {
	run := func() {
		ctx := drpctest.NewTracker(t)
		defer ctx.Close()
		defer ctx.Wait()

		buf := make([]byte, 20)
		st := New(ctx, 0, drpcwire.NewWriter(io.Discard, 0))

		ctx.Run(func(ctx context.Context) {
			for !st.IsTerminated() {
				err := st.HandlePacket(drpcwire.Packet{
					Data: buf,
					Kind: drpcwire.KindMessage,
				})
				if err != nil {
					return
				}
				for i := range buf {
					buf[i]++
				}
			}
		})

		ctx.Run(func(ctx context.Context) {
			for !st.IsTerminated() {
				_, err := st.RawRecv()
				if err != nil {
					return
				}
			}
		})

		ctx.Run(func(ctx context.Context) {
			st.Cancel(context.Canceled)
		})
	}

	for range 100 {
		run()
	}
}

func TestStream_SendCancelBusyDuringBlockedClose(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	defer func() { _ = pw.Close() }()

	st := New(ctx, 0, drpcwire.NewWriter(pw, 0))

	// launch a goroutine to close the stream
	ctx.Run(func(ctx context.Context) { _ = st.Close() })

	// read just 1 byte from the pipe to ensure that the Close has started
	_, err := pr.Read(make([]byte, 1))
	assert.NoError(t, err)
	assert.That(t, st.IsTerminated())

	// even though the stream is terminated, soft cancel should report that
	// the stream is still busy because the close is being sent.
	busy, err := st.SendCancel(context.Canceled)
	assert.NoError(t, err)
	assert.That(t, busy)
}

func TestStream_SendCancelWhileConcurrentWriteAndCloseBlocked(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	defer func() { _ = pw.Close() }()

	st := New(ctx, 0, drpcwire.NewWriter(pw, 0))

	// launch a goroutine to send a message
	ctx.Run(func(ctx context.Context) { _ = st.MsgSend([]byte("write"), byteEncoding{}) })

	// read just 1 byte from the pipe to ensure that the send has started
	_, err := pr.Read(make([]byte, 1))
	assert.NoError(t, err)

	// launch a goroutine to Close the stream
	ctx.Run(func(ctx context.Context) { _ = st.Close() })

	// we need to wait a little bit for Close to have the mutex acquired
	for st.mu.Unlocked() {
	}

	// SendCancel should report busy and not block forever
	busy, err := st.SendCancel(context.Canceled)
	assert.NoError(t, err)
	assert.That(t, busy)
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestStream_StopWrites(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	stop := errors.New("stop")

	t.Run("Write", func(t *testing.T) {
		var buf bytes.Buffer
		st := New(ctx, 0, drpcwire.NewWriter(&buf, 0))

		st.StopWrites(stop)
		assert.Equal(t, st.RawWrite(drpcwire.KindMessage, []byte("data")), stop)
		assert.Equal(t, buf.Len(), 0)
	})

	t.Run("Flush", func(t *testing.T) {
		var buf bytes.Buffer
		st := New(ctx, 0, drpcwire.NewWriter(&buf, 1024))

		assert.NoError(t, st.RawWrite(drpcwire.KindMessage, []byte("data")))
		st.StopWrites(stop)
		assert.Equal(t, st.RawFlush(), stop)
		assert.Equal(t, buf.Len(), 0)
	})

	// a write in progress stops before its next frame rather than finishing.
	t.Run("FrameBoundary", func(t *testing.T) {
		var st *Stream
		var buf []byte
		wr := drpcwire.NewWriter(writerFunc(func(p []byte) (int, error) {
			buf = append(buf, p...)
			st.StopWrites(stop)
			return len(p), nil
		}), 1)
		st = NewWithOptions(ctx, 0, wr, Options{SplitSize: 1})

		assert.Equal(t, st.RawWrite(drpcwire.KindMessage, []byte("data")), stop)

		// Count frames on the wire. Write boundaries can differ from frame
		// boundaries.
		frames := 0
		for {
			rem, _, ok, err := drpcwire.ParseFrame(buf)
			assert.NoError(t, err)
			if !ok {
				break
			}
			buf = rem
			frames++
		}
		assert.Equal(t, frames, 1)
		assert.Equal(t, len(buf), 0)
	})

	// terminal messages must not tell the remote that a stream that was cut
	// short finished cleanly, and must leave the stream for a soft cancel.
	t.Run("Terminal", func(t *testing.T) {
		for name, op := range map[string]func(*Stream) error{
			"Close":     func(st *Stream) error { return st.Close() },
			"CloseSend": func(st *Stream) error { return st.CloseSend() },
			"SendError": func(st *Stream) error { return st.SendError(errors.New("test")) },
		} {
			t.Run(name, func(t *testing.T) {
				var buf bytes.Buffer
				st := New(ctx, 0, drpcwire.NewWriter(&buf, 0))

				// Close is cleanup, so it does not report the stop again.
				want := stop
				if name == "Close" {
					want = nil
				}

				st.StopWrites(stop)
				assert.Equal(t, op(st), want)
				assert.Equal(t, buf.Len(), 0)
				assert.That(t, !st.IsTerminated())

				busy, err := st.SendCancel(context.Canceled)
				assert.NoError(t, err)
				assert.That(t, !busy)
				assert.That(t, st.IsTerminated())
				assert.That(t, buf.Len() > 0)
			})
		}
	})

	// a nil error must not make stopped writes and closes report success.
	t.Run("Nil", func(t *testing.T) {
		var buf bytes.Buffer
		st := New(ctx, 0, drpcwire.NewWriter(&buf, 0))

		st.StopWrites(nil)
		assert.That(t, errors.Is(st.RawWrite(drpcwire.KindMessage, []byte("data")), context.Canceled))
		assert.That(t, errors.Is(st.CloseSend(), context.Canceled))
		assert.Equal(t, buf.Len(), 0)
	})

	// once the stream is canceled, sends fail like they would without a stop.
	t.Run("AfterCancel", func(t *testing.T) {
		st := New(ctx, 0, drpcwire.NewWriter(io.Discard, 0))

		st.StopWrites(stop)
		st.Cancel(context.Canceled)
		assert.Equal(t, st.RawWrite(drpcwire.KindMessage, []byte("data")), io.EOF)
	})
}

func TestStream_Invoked(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	// every frame is flushed on its own, so the writer sees each one.
	var st *Stream
	var during []bool
	wr := drpcwire.NewWriter(writerFunc(func(p []byte) (int, error) {
		during = append(during, st.Invoked())
		return len(p), nil
	}), 1)
	st = NewWithOptions(ctx, 0, wr, Options{SplitSize: 1})

	assert.NoError(t, st.RawWrite(drpcwire.KindInvokeMetadata, []byte("meta")))
	assert.That(t, !st.Invoked())

	assert.NoError(t, st.RawWrite(drpcwire.KindInvoke, []byte("rpc")))
	assert.That(t, st.Invoked())
	assert.That(t, len(during) > 2)
	for _, invoked := range during {
		assert.That(t, !invoked)
	}
}

func TestStream_CheckFinished(t *testing.T) {
	t.Run("Signaling", func(t *testing.T) {
		st := New(t.Context(), 0, drpcwire.NewWriter(io.Discard, 0))
		st.sigs.term.Set(context.Canceled)
		// Pause the first finisher between claiming the context and closing Done.
		assert.That(t, st.ctxHold.CompareAndSwap(ctxFinish, ctxFinishing))
		st.checkFinished()
		assert.That(t, !st.IsFinished())
	})

	t.Run("Held", func(t *testing.T) {
		st := New(t.Context(), 0, drpcwire.NewWriter(io.Discard, 0))
		assert.That(t, st.HoldContext())
		st.Cancel(nil)
		assert.That(t, st.IsFinished())
		assert.NoError(t, st.Context().Err())
		st.ReleaseContext()
		assert.Equal(t, st.Context().Err(), context.Canceled)
	})

	// Releasing a held context before the stream finishes must not keep
	// the stream from finishing.
	t.Run("ReleasedEarly", func(t *testing.T) {
		st := New(t.Context(), 1, drpcwire.NewWriter(io.Discard, 0))
		assert.That(t, st.HoldContext())
		st.ReleaseContext()
		st.Cancel(nil)
		select {
		case <-st.Finished():
		default:
			t.Fatal("stream did not finish")
		}
	})
}

func TestStream_TryCancel(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	t.Run("Free", func(t *testing.T) {
		st := New(ctx, 0, drpcwire.NewWriter(io.Discard, 0))

		finished, ok := st.TryCancel(context.Canceled)
		assert.That(t, ok)
		assert.That(t, !finished)
		assert.That(t, st.IsFinished())
	})

	// a Close waiting for a write blocked in the transport holds the mutex.
	// TryCancel must not wait for it, and the Close must report the cancel
	// once the write fails.
	t.Run("Held", func(t *testing.T) {
		pr, pw := io.Pipe()
		st := New(ctx, 0, drpcwire.NewWriter(pw, 0))

		ctx.Run(func(context.Context) { _ = st.MsgSend([]byte("write"), byteEncoding{}) })
		_, err := pr.Read(make([]byte, 1))
		assert.NoError(t, err)

		closeErr := make(chan error, 1)
		ctx.Run(func(context.Context) { closeErr <- st.Close() })
		for st.mu.Unlocked() {
			runtime.Gosched() // a bare spin can starve the Close on one cpu
		}

		finished, ok := st.TryCancel(context.Canceled)
		assert.That(t, !ok)
		assert.That(t, !finished)

		_ = pr.Close()
		assert.That(t, errors.Is(<-closeErr, context.Canceled))
		assert.That(t, st.Cancel(context.Canceled))
	})

	// a nil error must not let operations that fail after the cancel report
	// success.
	t.Run("Nil", func(t *testing.T) {
		pr, pw := io.Pipe()
		st := New(ctx, 0, drpcwire.NewWriter(pw, 0))

		ctx.Run(func(context.Context) { _ = st.MsgSend([]byte("write"), byteEncoding{}) })
		_, err := pr.Read(make([]byte, 1))
		assert.NoError(t, err)

		closeErr := make(chan error, 1)
		ctx.Run(func(context.Context) { closeErr <- st.Close() })
		for st.mu.Unlocked() {
			runtime.Gosched() // a bare spin can starve the Close on one cpu
		}

		_, ok := st.TryCancel(nil)
		assert.That(t, !ok)

		_ = pr.Close()
		assert.That(t, errors.Is(<-closeErr, context.Canceled))
	})
}

// TestStream_CancelNil checks that canceling with a nil error does not let
// later operations report success.
func TestStream_CancelNil(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	for name, cancel := range map[string]func(*Stream){
		"Cancel":     func(st *Stream) { st.Cancel(nil) },
		"SendCancel": func(st *Stream) { _, _ = st.SendCancel(nil) },
	} {
		t.Run(name, func(t *testing.T) {
			st := New(ctx, 0, drpcwire.NewWriter(io.Discard, 0))

			cancel(st)

			recvErr := make(chan error, 1)
			go func() { recvErr <- st.MsgRecv(new([]byte), byteEncoding{}) }()

			select {
			case err := <-recvErr:
				assert.Error(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("receive on a stream canceled with nil blocked")
			}
		})
	}
}

func TestStream_RecvAfterRemoteErrorWithBufferedWrite(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	var buf bytes.Buffer
	st := New(ctx, 0, drpcwire.NewWriter(&buf, 1024))

	// the write stays buffered, so the first receive has something to flush.
	assert.NoError(t, st.RawWrite(drpcwire.KindMessage, []byte("unsent")))
	assert.NoError(t, st.HandlePacket(drpcwire.Packet{
		Data: drpcwire.MarshalError(errs.New("remote failure")),
		ID:   drpcwire.ID{Message: 1},
		Kind: drpcwire.KindError,
	}))

	_, err := st.RawRecv()
	assert.Error(t, err)
	assert.Equal(t, err.Error(), "remote failure")
}

// Messages too large for the pool reuse the stream's buffer, also for a
// smaller message afterwards. The pool isn't involved, so this holds under
// the race detector too.
func TestStream_LargeMessagesReuseBuffer(t *testing.T) {
	st := New(t.Context(), 1, drpcwire.NewWriter(io.Discard, 0))
	var large, small drpc.Message = make([]byte, 1<<20), make([]byte, 10)
	assert.NoError(t, st.MsgSend(large, byteEncoding{}))
	allocs := testing.AllocsPerRun(10, func() {
		assert.NoError(t, st.MsgSend(large, byteEncoding{}))
		assert.NoError(t, st.MsgSend(small, byteEncoding{}))
	})
	assert.Equal(t, allocs, 0.0)
	assert.Equal(t, cap(*st.slot) < 2<<20, true)
}

type zeroCopyEncoding struct{ byteEncoding }

func (zeroCopyEncoding) MarshalAppend(dst []byte, msg drpc.Message) ([]byte, error) {
	if msg == nil {
		return nil, io.ErrUnexpectedEOF
	}
	if len(dst) == 0 {
		return msg.([]byte), nil
	}
	return append(dst, msg.([]byte)...), nil
}

func TestStream_MsgSendPreservesInput(t *testing.T) {
	st := New(t.Context(), 1, drpcwire.NewWriter(io.Discard, 0))
	msg := []byte("bodytail")
	assert.That(t, errors.Is(st.MsgSend(nil, zeroCopyEncoding{}), io.ErrUnexpectedEOF))
	assert.NoError(t, st.MsgSend(msg[:4], zeroCopyEncoding{}))
	assert.NoError(t, st.MsgSend([]byte("next"), byteEncoding{}))
	assert.Equal(t, string(msg), "bodytail")
}

func TestStream_MsgSendBufferLimit(t *testing.T) {
	st := NewWithOptions(t.Context(), 1, drpcwire.NewWriter(io.Discard, 0), Options{MaximumBufferSize: maxPooled})
	assert.NoError(t, st.MsgSend(make([]byte, maxPooled+1), zeroCopyEncoding{}))
	assert.That(t, cap(*st.slot) <= maxPooled)
	assert.NoError(t, st.MsgSend(make([]byte, 2*maxPooled), byteEncoding{}))
	assert.That(t, cap(*st.slot) <= maxPooled)
}

func TestStream_SmallSendAfterLarge(t *testing.T) {
	for _, n := range []int{64 << 10, 1 << 20} {
		st := New(t.Context(), 1, drpcwire.NewWriter(io.Discard, 0))
		// A zero-copy result belongs to the message.
		assert.NoError(t, st.MsgSend(make([]byte, n), zeroCopyEncoding{}))
		assert.That(t, cap(*st.slot) <= maxPooled)
		assert.NoError(t, st.MsgSend([]byte("end"), zeroCopyEncoding{}))
		assert.That(t, cap(*st.slot) <= maxPooled)
		// A copy is kept for the next send, whatever its size.
		assert.NoError(t, st.MsgSend(make([]byte, n), byteEncoding{}))
		assert.That(t, cap(*st.slot) >= n)
		enc := new(trackingEncoding)
		assert.NoError(t, st.MsgSend([]byte("end"), enc))
		assert.Equal(t, enc.growths, 0)
	}
}

// Steady-state sends with a warm pool.
func BenchmarkStream_MsgSend(b *testing.B) {
	for _, size := range []int{16, 2 << 10} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			st := New(b.Context(), 1, drpcwire.NewWriter(io.Discard, 4096))
			var msg drpc.Message = make([]byte, size)
			b.ReportAllocs()
			for b.Loop() {
				if err := st.MsgSend(msg, byteEncoding{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

type trackingEncoding struct {
	byteEncoding
	growths int
}

func (e *trackingEncoding) MarshalAppend(dst []byte, msg drpc.Message) ([]byte, error) {
	if cap(dst) < len(msg.([]byte)) {
		e.growths++
	}
	return append(dst, msg.([]byte)...), nil
}

func TestStream_MarshalBufferResize(t *testing.T) {
	st := NewWithOptions(t.Context(), 1, drpcwire.NewWriter(io.Discard, 0), Options{MaximumBufferSize: 32 << 10})
	for _, n := range []int{16 << 10, 16 << 10, 30 << 10, 33 << 10} {
		assert.NoError(t, st.MsgSend(make([]byte, n), byteEncoding{}))
	}
	assert.Equal(t, cap(*st.slot), 32<<10)
}

func TestStream_VaryingMessageSizes(t *testing.T) {
	data := make([]byte, 67000)
	for name, size := range map[string]func(int) int{
		"growing": func(i int) int { return 66000 + i },
		"boundary": func(i int) int {
			if i%2 == 0 {
				return 4096
			}
			return 22
		},
		"alternating": func(i int) int {
			if i%2 == 0 {
				return 32 << 10
			}
			return 20
		},
		"pooled": func(i int) int { return 32000 + i },
	} {
		t.Run(name, func(t *testing.T) {
			st := New(t.Context(), 1, drpcwire.NewWriter(io.Discard, 0))
			enc := new(trackingEncoding)
			for i := range 128 {
				assert.NoError(t, st.MsgSend(data[:size(i)], enc))
			}
			if enc.growths > 2 {
				t.Fatalf("encoder grew its buffer %d times", enc.growths)
			}
		})
	}
}

func TestStream_InterleavedBuffers(t *testing.T) {
	for _, size := range []int{2048, 32 << 10} {
		big := New(t.Context(), 1, drpcwire.NewWriter(io.Discard, 0))
		small := NewWithOptions(t.Context(), 1, drpcwire.NewWriter(io.Discard, 0), Options{MaximumBufferSize: 512})
		enc := new(trackingEncoding)
		for range 64 {
			assert.NoError(t, big.MsgSend(make([]byte, size), enc))
			assert.NoError(t, small.MsgSend([]byte("msg"), byteEncoding{}))
		}
		assert.That(t, enc.growths <= 2)
	}
}

func TestStream_DecreasingMessageSizes(t *testing.T) {
	for _, size := range []int{2048, 16 << 10} {
		st := New(t.Context(), 1, drpcwire.NewWriter(io.Discard, 0))
		assert.NoError(t, st.MsgSend(make([]byte, 128<<10), byteEncoding{}))
		enc := new(trackingEncoding)
		msg := make([]byte, size)
		for range 16 {
			assert.NoError(t, st.MsgSend(msg, enc))
		}
		if enc.growths > 2 {
			t.Errorf("encoder grew %d times for %d byte messages", enc.growths, size)
		}
	}
}

func TestStream_OversizePreservesScratch(t *testing.T) {
	for _, limit := range []int{64 << 10, 128 << 10} {
		st := NewWithOptions(t.Context(), 1, drpcwire.NewWriter(io.Discard, 0), Options{MaximumBufferSize: limit})
		enc := new(trackingEncoding)
		for range 8 {
			assert.NoError(t, st.MsgSend(make([]byte, limit/2), enc))
			assert.NoError(t, st.MsgSend(make([]byte, limit+1), byteEncoding{}))
		}
		assert.Equal(t, enc.growths, 1)
		assert.That(t, cap(*st.slot) <= limit)
	}
}

func BenchmarkStream_InterleavedBuffers(b *testing.B) {
	for _, size := range []int{4096, 32 << 10} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			big, small := make([]byte, size), make([]byte, 22)
			w1, w2 := drpcwire.NewWriter(io.Discard, 4096), drpcwire.NewWriter(io.Discard, 4096)
			b.ReportAllocs()
			for b.Loop() {
				first := New(b.Context(), 1, w1)
				second := first
				if size > 4096 {
					second = New(b.Context(), 1, w2)
				}
				for range 64 {
					if err := first.MsgSend(big, byteEncoding{}); err != nil {
						b.Fatal(err)
					}
					if err := second.MsgSend(small, byteEncoding{}); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
