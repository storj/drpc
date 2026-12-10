// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcmanager

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zeebo/assert"

	"storj.io/drpc"
	"storj.io/drpc/drpctest"
	"storj.io/drpc/drpcwire"
	"storj.io/drpc/internal/drpcopts"
)

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestTimeout(t *testing.T) {
	tr := make(blockingTransport)
	man := NewWithOptions(tr, Options{
		InactivityTimeout: time.Millisecond,
	})
	defer func() { _ = man.Close() }()

	_, _, err := man.NewServerStream(t.Context())
	assert.That(t, errors.Is(err, context.DeadlineExceeded))
}

type blockingTransport chan struct{}

func (b blockingTransport) Read(p []byte) (n int, err error)  { <-b; return 0, io.EOF }
func (b blockingTransport) Write(p []byte) (n int, err error) { <-b; return 0, io.EOF }
func (b blockingTransport) Close() error                      { close(b); return nil }

func TestUnblocked_NoCancel(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	cconn, sconn := net.Pipe()
	defer func() { _ = cconn.Close() }()
	defer func() { _ = sconn.Close() }()

	cman := New(cconn)
	defer func() { _ = cman.Close() }()

	sman := New(sconn)
	defer func() { _ = sman.Close() }()

	ctx.Run(func(ctx context.Context) {
		stream, err := cman.NewClientStream(ctx, "rpc")
		assert.NoError(t, err)
		defer func() { _ = stream.Close() }()

		assert.NoError(t, stream.RawWrite(drpcwire.KindInvoke, []byte("invoke")))
		assert.NoError(t, stream.RawWrite(drpcwire.KindMessage, []byte("message")))
		assert.NoError(t, stream.RawFlush())
		assert.That(t, !closed(cman.Unblocked()))

		assert.NoError(t, stream.Close())
		assert.That(t, closed(cman.Unblocked()))
	})

	ctx.Run(func(ctx context.Context) {
		stream, _, err := sman.NewServerStream(ctx)
		assert.NoError(t, err)
		defer func() { _ = stream.Close() }()

		_, err = stream.RawRecv()
		assert.NoError(t, err)

		_, err = stream.RawRecv()
		assert.That(t, errors.Is(err, io.EOF))
	})

	ctx.Wait()
}

func TestUnblocked_SoftCancel(t *testing.T) {
	run := func(t *testing.T, softCancel bool) {
		ctx := drpctest.NewTracker(t)
		defer ctx.Close()

		tr := newBlockedTransport()
		man := NewWithOptions(tr, Options{SoftCancel: softCancel})
		defer func() { _ = man.Close() }()
		defer tr.setReadOpen(true)
		defer tr.setWriteOpen(true)

		for i := range 10 {
			func() {
				subctx, cancel := context.WithCancel(ctx)
				defer cancel()

				stream, err := man.NewClientStream(subctx, "rpc")
				if softCancel {
					assert.NoError(t, err)
				} else if i > 0 {
					assert.Error(t, err)
					return
				}
				defer func() { _ = stream.Close() }()
				assert.NoError(t, stream.RawWrite(drpcwire.KindInvoke, []byte("rpc")))

				assert.That(t, !closed(man.Unblocked()))
				cancel()

				// temporary unblock writing to allow the stream to finish soft cancel
				tr.setWriteOpen(true)
				<-man.Unblocked()
				tr.setWriteOpen(false)
			}()
		}
	}

	t.Run("Enabled", func(t *testing.T) { run(t, true) })
	t.Run("Disabled", func(t *testing.T) { run(t, false) })
}

// TestSoftCancel_Grace covers the case that a stream is sending when its context
// is canceled. Without a grace period the transport is destroyed; with one, the
// send is given a bounded chance to finish so the cancel can be delivered and the
// transport kept.
func TestSoftCancel_Grace(t *testing.T) {
	// run parks a send in the transport, cancels the stream, calls release
	// once the cancel has observed the stream as busy, and returns the
	// reported outcome and the manager.
	run := func(t *testing.T, ctx *drpctest.Tracker, grace time.Duration, release func(*blockedTransport)) (string, *Manager) {
		outcomes := make(chan string, 1)

		tr := newBlockedTransport()
		opts := Options{SoftCancel: true, SoftCancelGrace: grace}
		drpcopts.SetManagerCancelCB(&opts.Internal, func(o string) {
			select {
			case outcomes <- o:
			default:
			}
		})

		man := NewWithOptions(tr, opts)
		t.Cleanup(func() { _ = man.Close() })
		t.Cleanup(func() { tr.setReadOpen(true) })

		subctx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)

		stream, err := man.NewClientStream(subctx, "rpc")
		assert.NoError(t, err)
		t.Cleanup(func() { _ = stream.Close() })
		assert.NoError(t, stream.RawWrite(drpcwire.KindInvoke, []byte("rpc")))

		// hold the stream's write mutex the way a concurrent send would, by
		// parking an in-flight flush inside the transport. it is not tracked,
		// because release may leave it parked until cleanup reopens writes.
		go func() {
			_ = stream.RawWrite(drpcwire.KindMessage, []byte("message"))
			_ = stream.RawFlush()
		}()

		// wait until the flush is actually parked in the transport, so the cancel
		// below reliably observes the stream as busy.
		tr.waitWriting()

		// cleanups run last first, so this unparks the send before the stream
		// Close cleanup waits on it.
		t.Cleanup(func() { tr.setWriteOpen(true) })

		// give the manager a chance to see the send as busy before releasing
		// it. the outcome must not depend on which happens first.
		time.AfterFunc(50*time.Millisecond, func() { release(tr) })

		cancel()

		select {
		case outcome := <-outcomes:
			return outcome, man
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for a cancel outcome")
			return "", nil
		}
	}

	openWrites := func(tr *blockedTransport) { tr.setWriteOpen(true) }

	t.Run("NoGrace", func(t *testing.T) {
		ctx := drpctest.NewTracker(t)
		defer ctx.Close()

		// the send stays parked until cleanup, so the cancel is always busy.
		outcome, man := run(t, ctx, 0, func(*blockedTransport) {})
		assert.Equal(t, outcome, cancelBusy)

		select {
		case <-man.Closed():
		case <-time.After(5 * time.Second):
			t.Fatal("transport not closed after busy cancel")
		}
	})

	t.Run("Grace", func(t *testing.T) {
		ctx := drpctest.NewTracker(t)
		defer ctx.Close()

		outcome, man := run(t, ctx, time.Second, openWrites)
		assert.Equal(t, outcome, cancelClean)
		assert.That(t, !closed(man.Closed()))
	})

	// the original send finishes within the grace period, but the cancel
	// write that follows stalls. the grace period must still bound it.
	t.Run("StalledCancelWrite", func(t *testing.T) {
		ctx := drpctest.NewTracker(t)
		defer ctx.Close()

		start := time.Now()
		outcome, man := run(t, ctx, 200*time.Millisecond, func(tr *blockedTransport) { tr.allowWrites(1) })
		assert.Equal(t, outcome, cancelBusy)
		assert.That(t, time.Since(start) < 5*time.Second)

		select {
		case <-man.Closed():
		case <-time.After(5 * time.Second):
			t.Fatal("transport not closed after grace elapsed")
		}
	})
}

// TestSoftCancel_GraceStalledFirstCancelWrite checks that the grace period
// bounds the cancel write even when the stream is not busy, so the first
// attempt goes straight to a stalled transport.
func TestSoftCancel_GraceStalledFirstCancelWrite(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	tr := newBlockedTransport()
	man := NewWithOptions(tr, Options{SoftCancel: true, SoftCancelGrace: 100 * time.Millisecond})
	defer func() { _ = man.Close() }()
	defer tr.setReadOpen(true)
	defer tr.setWriteOpen(true)

	subctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := man.NewClientStream(subctx, "rpc")
	assert.NoError(t, err)
	assert.NoError(t, stream.RawWrite(drpcwire.KindInvoke, []byte("rpc")))
	cancel()

	select {
	case <-man.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("stalled cancel write outlived the grace period")
	}
}

// TestSoftCancel_GraceTerminated checks that a manager closed during the grace
// period stops waiting for it.
func TestSoftCancel_GraceTerminated(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	outcomes := make(chan string, 1)

	tr := newBlockedTransport()
	opts := Options{SoftCancel: true, SoftCancelGrace: time.Hour}
	drpcopts.SetManagerCancelCB(&opts.Internal, func(o string) { outcomes <- o })

	man := NewWithOptions(tr, opts)
	defer func() { _ = man.Close() }()
	defer tr.setReadOpen(true)
	defer tr.setWriteOpen(true)

	subctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := man.NewClientStream(subctx, "rpc")
	assert.NoError(t, err)
	assert.NoError(t, stream.RawWrite(drpcwire.KindInvoke, []byte("rpc")))

	// park a send so that the cancel is busy and waits out the grace period.
	ctx.Run(func(context.Context) { _ = stream.RawFlush() })
	tr.waitWriting()
	cancel()

	// the semaphore is released just before the grace wait starts.
	for man.sem.Full() {
		time.Sleep(time.Millisecond)
	}

	// Close blocks until the parked send is released by the deferred cleanup.
	go func() { _ = man.Close() }()

	select {
	case o := <-outcomes:
		assert.Equal(t, o, cancelBusy)
	case <-time.After(5 * time.Second):
		t.Fatal("grace wait outlived the manager")
	}
}

// TestSoftCancel_GraceBackToBackSends checks that a caller that keeps sending
// after the cancel cannot keep the stream busy for the whole grace period: new
// sends fail so only the one in flight has to finish.
func TestSoftCancel_GraceBackToBackSends(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	outcomes := make(chan string, 1)

	// each send holds the write lock for a while, as a real one would, so
	// there is little room between back to back sends.
	tr := newBlockedTransport()
	tr.wd = time.Millisecond
	opts := Options{SoftCancel: true, SoftCancelGrace: 5 * time.Second}
	drpcopts.SetManagerCancelCB(&opts.Internal, func(o string) { outcomes <- o })

	man := NewWithOptions(tr, opts)
	defer func() { _ = man.Close() }()
	defer tr.setReadOpen(true)

	subctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := man.NewClientStream(subctx, "rpc")
	assert.NoError(t, err)
	assert.NoError(t, stream.RawWrite(drpcwire.KindInvoke, []byte("rpc")))

	sendErr := make(chan error, 1)
	ctx.Run(func(context.Context) {
		for {
			if err := stream.RawWrite(drpcwire.KindMessage, []byte("message")); err != nil {
				sendErr <- err
				return
			}
			if err := stream.RawFlush(); err != nil {
				sendErr <- err
				return
			}
		}
	})

	tr.waitWriting()
	cancel()
	time.AfterFunc(50*time.Millisecond, func() { tr.setWriteOpen(true) })

	start := time.Now()
	assert.Equal(t, <-outcomes, cancelClean)
	assert.That(t, time.Since(start) < time.Second)
	assert.That(t, !closed(man.Closed()))
	assert.Error(t, <-sendErr)
}

// TestSoftCancel_BeforeInvoke checks that a client stream canceled before its
// invoke is fully written is hard canceled: the remote has no stream for a
// cancel to go to and would wait for one forever, wedging the transport.
func TestSoftCancel_BeforeInvoke(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	cconn, sconn := net.Pipe()
	defer func() { _ = sconn.Close() }()
	go func() { _, _ = io.Copy(io.Discard, sconn) }()

	outcomes := make(chan string, 1)
	opts := Options{SoftCancel: true, SoftCancelGrace: time.Second}
	drpcopts.SetManagerCancelCB(&opts.Internal, func(o string) { outcomes <- o })
	man := NewWithOptions(cconn, opts)
	defer func() { _ = man.Close() }()

	subctx, cancel := context.WithCancel(ctx)
	stream, err := man.NewClientStream(subctx, "rpc")
	assert.NoError(t, err)
	assert.NoError(t, stream.RawWrite(drpcwire.KindInvokeMetadata, []byte("meta")))
	cancel()

	select {
	case <-man.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("transport kept after canceling an uninvoked stream")
	}

	assert.Equal(t, recvOutcome(t, outcomes), cancelBusy)
}

// TestSoftCancel_Server checks that server streams, whose invoke the remote
// always sent, are still soft canceled.
func TestSoftCancel_Server(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	cconn, sconn := net.Pipe()
	defer func() { _ = cconn.Close() }()
	defer func() { _ = sconn.Close() }()

	cman := New(cconn)
	defer func() { _ = cman.Close() }()

	outcomes := make(chan string, 1)
	opts := Options{SoftCancel: true}
	drpcopts.SetManagerCancelCB(&opts.Internal, func(o string) { outcomes <- o })
	sman := NewWithOptions(sconn, opts)
	defer func() { _ = sman.Close() }()

	ctx.Run(func(ctx context.Context) {
		stream, err := cman.NewClientStream(ctx, "rpc")
		assert.NoError(t, err)
		assert.NoError(t, stream.RawWrite(drpcwire.KindInvoke, []byte("rpc")))
		_ = stream.RawFlush() // may see the cancel the test sends next
	})

	subctx, cancel := context.WithCancel(ctx)
	defer cancel()

	_, _, err := sman.NewServerStream(subctx)
	assert.NoError(t, err)
	cancel()

	assert.Equal(t, recvOutcome(t, outcomes), cancelClean)
	assert.That(t, !closed(sman.Closed()))
}

func recvOutcome(t *testing.T, outcomes <-chan string) string {
	t.Helper()

	select {
	case o := <-outcomes:
		return o
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a cancel outcome")
		return ""
	}
}

// TestCancel_BlockedInvokeAndClose checks that canceling a stream whose
// invoke write is stuck in the transport, while a Close waits for that write
// while holding the stream mutex, still tears the transport down instead of
// waiting on the mutex.
func TestCancel_BlockedInvokeAndClose(t *testing.T) {
	run := func(t *testing.T, soft bool) {
		ctx := drpctest.NewTracker(t)
		defer ctx.Close()

		cconn, sconn := net.Pipe()
		defer func() { _ = sconn.Close() }()

		// every frame is flushed on its own, so the invoke write blocks in
		// the transport before the stream counts as invoked.
		man := NewWithOptions(cconn, Options{WriterBufferSize: 1, SoftCancel: soft, SoftCancelGrace: time.Millisecond})
		defer func() { _ = man.Close() }()

		subctx, cancel := context.WithCancel(ctx)
		defer cancel()

		stream, err := man.NewClientStream(subctx, "rpc")
		assert.NoError(t, err)

		// reading one byte shows the write has started, and the remote reads
		// nothing more, so it stays blocked.
		ctx.Run(func(context.Context) { _ = stream.RawWrite(drpcwire.KindInvoke, []byte("rpc")) })
		_, err = sconn.Read(make([]byte, 1))
		assert.NoError(t, err)

		// Close takes the stream mutex and then waits for the write. There
		// is no way to observe it holding the mutex, so give it a moment.
		closeErr := make(chan error, 1)
		ctx.Run(func(context.Context) { closeErr <- stream.Close() })
		time.Sleep(10 * time.Millisecond)
		cancel()

		select {
		case <-man.Closed():
		case <-time.After(5 * time.Second):
			t.Fatal("transport not closed after canceling a blocked stream")
		}

		// the cancel is recorded before the transport closes, so the Close
		// reports it rather than the write failing on the closed transport.
		// if the cancel won the race for the mutex instead, the Close found
		// the stream already canceled and reports nothing.
		err = <-closeErr
		assert.That(t, err == nil || errors.Is(err, context.Canceled))
	}

	t.Run("Soft", func(t *testing.T) { run(t, true) })
	t.Run("Hard", func(t *testing.T) { run(t, false) })
}

type blockedTransport struct {
	mu *sync.Mutex
	co *sync.Cond
	ro bool
	wo bool
	rn int // number of reads currently blocked
	wn int // number of writes currently blocked
	wa int // number of writes allowed through while writes are closed

	wd time.Duration // how long each write takes once let through
}

func newBlockedTransport() *blockedTransport {
	mu := new(sync.Mutex)
	co := sync.NewCond(mu)
	return &blockedTransport{
		mu: mu,
		co: co,
	}
}

func (b *blockedTransport) setWriteOpen(open bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.wo = open
	b.co.Broadcast()
}

func (b *blockedTransport) setReadOpen(open bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.ro = open
	b.co.Broadcast()
}

func (b *blockedTransport) wait(p int, rw *bool, n *int) (int, error) {
	if n == &b.wn && b.wd > 0 {
		defer time.Sleep(b.wd) // runs after the mutex is released
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	*n++
	b.co.Broadcast()
	defer func() { *n-- }()

	for !*rw {
		if n == &b.wn && b.wa > 0 {
			b.wa--
			break
		}
		b.co.Wait()
	}
	return p, nil
}

// allowWrites lets n blocked or future writes through while writes are closed.
func (b *blockedTransport) allowWrites(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.wa += n
	b.co.Broadcast()
}

// waitWriting blocks until at least one Write is parked in the transport.
func (b *blockedTransport) waitWriting() {
	b.mu.Lock()
	defer b.mu.Unlock()

	for b.wn == 0 {
		b.co.Wait()
	}
}

func (b *blockedTransport) Read(p []byte) (n int, err error)  { return b.wait(len(p), &b.ro, &b.rn) }
func (b *blockedTransport) Write(p []byte) (n int, err error) { return b.wait(len(p), &b.wo, &b.wn) }
func (b *blockedTransport) Close() error                      { return nil }

type failWriteTransport struct {
	closed chan struct{}
	err    error // returned from Write, or a generic error if nil
}

func (f failWriteTransport) Read(p []byte) (int, error) { <-f.closed; return 0, io.EOF }
func (f failWriteTransport) Close() error               { close(f.closed); return nil }
func (f failWriteTransport) Write(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	return 0, errors.New("write failed")
}

// TestWriteErrorCloses checks that a failed write closes the manager: the
// writer's error is sticky, so the transport must not be reused.
func TestWriteErrorCloses(t *testing.T) {
	man := New(failWriteTransport{closed: make(chan struct{})})
	defer func() { _ = man.Close() }()

	stream, err := man.NewClientStream(t.Context(), "rpc")
	assert.NoError(t, err)
	assert.NoError(t, stream.RawWrite(drpcwire.KindInvoke, []byte("rpc")))
	assert.Error(t, stream.RawFlush())
	assert.That(t, closed(man.Closed()))
}

type shortWriteTransport struct{ failWriteTransport }

func (shortWriteTransport) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestShortWriteCloses(t *testing.T) {
	man := New(shortWriteTransport{failWriteTransport{closed: make(chan struct{})}})
	defer func() { _ = man.Close() }()
	_, err := (transportWriter{man}).Write([]byte("rpc"))
	assert.That(t, errors.Is(err, io.ErrShortWrite))
	assert.That(t, closed(man.Closed()))
}

func TestShortWritevCloses(t *testing.T) {
	man := New(shortWriteTransport{failWriteTransport{closed: make(chan struct{})}})
	defer func() { _ = man.Close() }()
	bufs := net.Buffers{[]byte("header"), []byte("body")}
	_, err := (vecTransportWriter{transportWriter{man}}).WriteBuffers(&bufs)
	assert.That(t, errors.Is(err, io.ErrShortWrite))
	assert.That(t, closed(man.Closed()))
}

// TestWriteErrorReset checks that a connection reset seen by a write closes
// the manager with a drpc.ClosedError, the same as one seen by a read.
func TestWriteErrorReset(t *testing.T) {
	reset := &net.OpError{Op: "write", Err: syscall.ECONNRESET}
	man := New(failWriteTransport{closed: make(chan struct{}), err: reset})
	defer func() { _ = man.Close() }()

	stream, err := man.NewClientStream(t.Context(), "rpc")
	assert.NoError(t, err)
	assert.NoError(t, stream.RawWrite(drpcwire.KindInvoke, []byte("rpc")))
	assert.Error(t, stream.RawFlush())

	_, err = man.NewClientStream(t.Context(), "rpc")
	assert.That(t, drpc.ClosedError.Has(err))
}

// TestSoftCancel_WriteError checks that a cancel that fails to write is
// reported as an error and closes the transport.
func TestSoftCancel_WriteError(t *testing.T) {
	run := func(t *testing.T, grace time.Duration, want ...string) {
		outcomes := make(chan string, 1)
		opts := Options{SoftCancel: true, SoftCancelGrace: grace}
		drpcopts.SetManagerCancelCB(&opts.Internal, func(o string) { outcomes <- o })

		man := NewWithOptions(failWriteTransport{closed: make(chan struct{})}, opts)
		defer func() { _ = man.Close() }()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stream, err := man.NewClientStream(ctx, "rpc")
		assert.NoError(t, err)
		assert.NoError(t, stream.RawWrite(drpcwire.KindInvoke, []byte("rpc")))
		cancel()

		select {
		case o := <-outcomes:
			assert.That(t, o == want[0] || o == want[len(want)-1])
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for a cancel outcome")
		}
		<-man.Closed()
	}

	t.Run("NoGrace", func(t *testing.T) { run(t, 0, cancelError) })

	// the failed write closes the manager, which also ends the grace wait, so
	// the attempt can lose the race to report its error.
	t.Run("Grace", func(t *testing.T) { run(t, time.Second, cancelError, cancelBusy) })
}

// countingTCPConn overrides Write but inherits the socket's writev.
type countingTCPConn struct {
	*net.TCPConn
	mu      sync.Mutex
	written int
}

func (c *countingTCPConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.written += len(p)
	c.mu.Unlock()
	return c.TCPConn.Write(p)
}

// A promoted writev would bypass the wrapper's Write.
func TestLargeFrameUsesWrapperWrite(t *testing.T) {
	lis, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	defer func() { _ = lis.Close() }()

	done := make(chan int, 1)
	go func() {
		conn, err := lis.Accept()
		if err != nil {
			done <- -1
			return
		}
		defer func() { _ = conn.Close() }()
		n, _ := io.Copy(io.Discard, conn)
		done <- int(n)
	}()

	raw, err := new(net.Dialer).DialContext(t.Context(), "tcp", lis.Addr().String())
	assert.NoError(t, err)
	conn := &countingTCPConn{TCPConn: raw.(*net.TCPConn)}

	man := New(conn)
	stream, err := man.NewClientStream(t.Context(), "rpc")
	assert.NoError(t, err)
	assert.NoError(t, stream.RawWrite(drpcwire.KindInvoke, []byte("rpc")))
	assert.NoError(t, stream.RawWrite(drpcwire.KindMessage, make([]byte, 64<<10)))
	assert.NoError(t, stream.RawFlush())
	assert.NoError(t, man.Close())

	conn.mu.Lock()
	written := conn.written
	conn.mu.Unlock()
	assert.Equal(t, written, <-done)
	assert.That(t, written > 64<<10)
}

// Exercise the direct socket path and verify that a failed writev terminates
// both the stream and the manager.
func TestLargeFrameWritev(t *testing.T) {
	lis, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	defer func() { _ = lis.Close() }()

	raw, err := new(net.Dialer).DialContext(t.Context(), "tcp", lis.Addr().String())
	assert.NoError(t, err)
	srv, err := lis.Accept()
	assert.NoError(t, err)
	defer func() { _ = srv.Close() }()

	man := New(raw)
	defer func() { _ = man.Close() }()

	data := bytes.Repeat([]byte("x"), 64<<10)
	stream, err := man.NewClientStream(t.Context(), "rpc")
	assert.NoError(t, err)
	assert.NoError(t, stream.RawWrite(drpcwire.KindMessage, data))

	pkt, err := drpcwire.NewReader(srv).ReadPacket()
	assert.NoError(t, err)
	assert.Equal(t, pkt.Kind, drpcwire.KindMessage)
	assert.That(t, bytes.Equal(pkt.Data, data))

	// Keep the read side open so only the failed write can close man.
	assert.NoError(t, raw.(*net.TCPConn).CloseWrite())
	assert.Error(t, stream.RawWrite(drpcwire.KindMessage, data))
	select {
	case <-man.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("writev failure did not terminate the manager")
	}
}

// NewServerStream must report the decode error and leave the reader able to
// process the next invoke.
func TestNewServerStreamBadMetadata(t *testing.T) {
	cconn, sconn := net.Pipe()
	defer func() { _ = cconn.Close() }()
	man := New(sconn)
	defer func() { _ = man.Close() }()

	go func() {
		wr := drpcwire.NewWriter(cconn, 0)
		_ = wr.WritePacket(drpcwire.Packet{ID: drpcwire.ID{Stream: 1, Message: 1}, Kind: drpcwire.KindInvokeMetadata, Data: []byte{0xff}})
		_ = wr.WritePacket(drpcwire.Packet{ID: drpcwire.ID{Stream: 1, Message: 2}, Kind: drpcwire.KindInvoke, Data: []byte("bad")})
		_ = wr.Flush()
	}()

	_, _, err := man.NewServerStream(t.Context())
	assert.Error(t, err)

	stream, rpc, err := man.NewServerStream(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, rpc, "bad")
	assert.Equal(t, stream.ID(), uint64(1))
}
