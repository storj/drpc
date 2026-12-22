// Copyright (C) 2022 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcpool

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeebo/assert"

	"storj.io/drpc"
	"storj.io/drpc/drpcconn"
	"storj.io/drpc/drpctest"
)

func TestPoolReuse(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	pool := New[string, Conn](Options{
		Capacity:    2,
		KeyCapacity: 1,
	})
	defer func() { _ = pool.Close() }()

	count := 0
	dial := func(ctx context.Context, key string) (Conn, error) {
		count++
		return new(callbackConn), nil
	}
	check := func(conn drpc.Conn, expected int) {
		t.Helper()
		_ = conn.Invoke(ctx, "", nil, nil, nil)
		assert.Equal(t, count, expected)
	}

	conn1 := pool.Get(ctx, "key1", dial)
	conn2 := pool.Get(ctx, "key2", dial)
	conn3 := pool.Get(ctx, "key3", dial)
	assert.Equal(t, count, 0) // lazily dial

	check(conn1, 1) // conn1's first invoke dials
	check(conn1, 1) // conn1 reuses the connection
	check(conn2, 2) // conn2's first invoke dials
	check(conn2, 2) // conn2 reuses the connection
	check(conn1, 2) // conn1 still reuses the connection
	check(conn3, 3) // conn3's first invoke dials
	check(conn1, 3) // conn1 has not been evicted because it was used most recently
	check(conn2, 4) // conn2 was evicted so it needs another dial
}

func TestPoolConcurrency(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	pool := New[string, Conn](Options{
		Capacity:    2,
		KeyCapacity: 1,
	})
	defer func() { _ = pool.Close() }()

	count := 0
	uc1 := new(callbackConn)
	uc2 := new(callbackConn)
	dial := func(ctx context.Context, key string) (Conn, error) {
		count++
		return map[string]Conn{"key1": uc1, "key2": uc2}[key], nil
	}

	conn1 := pool.Get(ctx, "key1", dial)
	conn2 := pool.Get(ctx, "key2", dial)

	// ensure we can open multiple concurrent streams to the same destination by dialing more.
	stream1_1, err := conn1.NewStream(ctx, "", nil)
	assert.NoError(t, err)
	assert.Equal(t, count, 1)

	stream1_2, err := conn1.NewStream(ctx, "", nil)
	assert.NoError(t, err)
	assert.Equal(t, count, 2)

	stream1_3, err := conn1.NewStream(ctx, "", nil)
	assert.NoError(t, err)
	assert.Equal(t, count, 3)

	// ensure we can open multiple concurrent streams to other destinations.
	stream2_1, err := conn2.NewStream(ctx, "", nil)
	assert.NoError(t, err)
	assert.Equal(t, count, 4)

	// close the stream and wait for it to be replaced.
	_ = stream2_1.Close()
	<-stream2_1.Context().Done()

	// ensure that it was replaced and that making a new stream does not dial.
	stream2_2, err := conn2.NewStream(ctx, "", nil)
	assert.NoError(t, err)
	assert.Equal(t, count, 4)

	// close all of the concurrent streams and wait for them to be replaced.
	_ = stream2_2.Close()
	<-stream2_2.Context().Done()
	_ = stream1_1.Close()
	<-stream1_1.Context().Done()
	_ = stream1_2.Close()
	<-stream1_2.Context().Done()
	_ = stream1_3.Close()
	<-stream1_3.Context().Done()

	// ensure that it was replaced and that making a new stream does not dial.
	stream1_4, err := conn1.NewStream(ctx, "", nil)
	assert.NoError(t, err)
	assert.Equal(t, count, 4)

	// clean up.
	_ = stream1_4.Close()
	<-stream1_4.Context().Done()
}

// TestPool_Expiration checks that inserted entries expire eventually.
func TestPool_Expiration(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	closed := make(chan string, 1)
	pool := New[string, Conn](Options{Expiration: time.Nanosecond})
	defer func() { _ = pool.Close() }()

	useConn(ctx, pool, closed, "key")
	assert.Equal(t, <-closed, "key")
}

// TestPool_Stale checks that the stale predicate is called on Take.
func TestPool_Stale(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	calls := 0
	pool := New[string, Conn](Options{})
	defer func() { _ = pool.Close() }()

	conn := pool.Get(ctx, "key", func(ctx context.Context, key string) (Conn, error) {
		calls++
		return &callbackConn{ClosedFn: func() <-chan struct{} { return closedCh }}, nil
	})

	// an invoke should cause a dial
	invoke(ctx, conn)
	assert.Equal(t, calls, 1)

	// another invoke should cause another dial because the conn is considered closed
	invoke(ctx, conn)
	assert.Equal(t, calls, 2)
}

// TestPool_Capacity checks that total capacity limits are enforced.
func TestPool_Capacity(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	closed := make(chan string, 1)
	pool := New[string, Conn](Options{Capacity: 1})
	defer func() { _ = pool.Close() }()

	// using key0 should remain in the pool
	useConn(ctx, pool, closed, "key0")
	assert.Equal(t, len(closed), 0)

	// using key1 should evict key0
	useConn(ctx, pool, closed, "key1")
	assert.Equal(t, len(closed), 1)
	assert.Equal(t, <-closed, "key0")

	// close the pool and key1 should be closed
	_ = pool.Close()
	assert.Equal(t, len(closed), 1)
	assert.Equal(t, <-closed, "key1")
}

// TestPool_Capacity_Expiration checks that capacity limits are enforced
// even if expiration is set.
func TestPool_Capacity_Expiration(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	closed := make(chan string, 1)
	pool := New[string, Conn](Options{
		Capacity:   1,
		Expiration: time.Hour,
	})
	defer func() { _ = pool.Close() }()

	// using key0 should remain in the pool
	useConn(ctx, pool, closed, "key0")
	assert.Equal(t, len(closed), 0)

	// using key1 should evict key0
	useConn(ctx, pool, closed, "key1")
	assert.Equal(t, len(closed), 1)
	assert.Equal(t, <-closed, "key0")

	// close the pool and key1 should be closed
	_ = pool.Close()
	assert.Equal(t, len(closed), 1)
	assert.Equal(t, <-closed, "key1")
}

// TestPool_Capacity_Negative checks that negative capacities cache nothing.
func TestPool_Capacity_Negative(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	closed := make(chan string, 1)
	pool := New[string, Conn](Options{Capacity: -1})
	defer func() { _ = pool.Close() }()

	useConn(ctx, pool, closed, "key0")
	assert.Equal(t, len(closed), 1)
	assert.Equal(t, <-closed, "key0")
}

func TestPool_Capacity_SameKey(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts Options
		keys []string
	}{
		{name: "single", opts: Options{Capacity: 1}, keys: []string{"key"}},
		{name: "key capacity", opts: Options{Capacity: 1, KeyCapacity: 2}, keys: []string{"key"}},
		{name: "expiration", opts: Options{Capacity: 1, Expiration: time.Hour}, keys: []string{"key"}},
		{name: "mixed keys", opts: Options{Capacity: 2}, keys: []string{"key", "other"}},
		{name: "remaining entry", opts: Options{Capacity: 2}, keys: []string{"key", "key"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pool := New[string, Conn](tt.opts)
			defer func() { _ = pool.Close() }()

			closed := make(chan int, len(tt.keys)+1)
			blocked := make(chan struct{})
			for i, key := range tt.keys {
				pool.Put(key, &callbackConn{
					CloseFn:     func() error { closed <- i; return nil },
					UnblockedFn: func() <-chan struct{} { return blocked },
				})
			}

			replacement := new(callbackConn)
			pool.Put("key", replacement)
			assert.Equal(t, len(closed), 1)
			assert.Equal(t, <-closed, 0)

			conn, ok := pool.Take("key")
			assert.That(t, ok)
			assert.Equal(t, conn, Conn(replacement))
			assert.NoError(t, pool.Close())
			assert.Equal(t, len(closed), len(tt.keys)-1)
		})
	}
}

func TestPool_Capacity_SameKeyThenOther(t *testing.T) {
	pool := New[string, Conn](Options{Capacity: 1})
	defer func() { _ = pool.Close() }()

	closed := make(chan string, 3)
	for _, name := range []string{"first", "second", "other"} {
		key := "key"
		if name == "other" {
			key = name
		}
		pool.Put(key, &callbackConn{CloseFn: func() error { closed <- name; return nil }})
	}

	assert.Equal(t, len(closed), 2)
	assert.Equal(t, <-closed, "first")
	assert.Equal(t, <-closed, "second")
	assert.NoError(t, pool.Close())
	assert.Equal(t, len(closed), 1)
	assert.Equal(t, <-closed, "other")
}

func TestPool_Capacity_SameKeyReuse(t *testing.T) {
	pool := New[string, Conn](Options{Capacity: 1})
	defer func() { _ = pool.Close() }()

	blocked := make(chan struct{})
	dials := 0
	conn := pool.Get(t.Context(), "key", func(ctx context.Context, key string) (Conn, error) {
		dials++
		if dials == 1 {
			return &callbackConn{UnblockedFn: func() <-chan struct{} { return blocked }}, nil
		}
		return new(callbackConn), nil
	})

	for range 3 {
		assert.NoError(t, conn.Invoke(t.Context(), "", nil, nil, nil))
	}
	assert.Equal(t, dials, 2)
}

// TestPool_ExpirationRace checks that an expiration callback that fires
// while another path removes the entry does not remove it a second time.
func TestPool_ExpirationRace(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts Options
		op   func(pool *Pool[string, Conn])
	}{
		{name: "none", opts: Options{}},
		{name: "take", opts: Options{}, op: func(pool *Pool[string, Conn]) { pool.Take("key") }},
		{name: "capacity", opts: Options{Capacity: 1}},
		{name: "key capacity", opts: Options{KeyCapacity: 1}},
		{name: "close", opts: Options{}, op: func(pool *Pool[string, Conn]) { _ = pool.Close() }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.opts.Expiration = time.Hour
			pool := New[string, Conn](tt.opts)
			defer func() { _ = pool.Close() }()

			pool.Put("key", new(callbackConn))
			ent := pool.entries["key"].head

			// stopping the timer makes the pool believe the callback is
			// pending, as if it fired and is waiting on the mutex.
			ent.exp.Stop()
			if tt.op != nil {
				tt.op(pool)
			}

			replacement := new(callbackConn)
			pool.Put("key", replacement)
			pool.expireEntry(ent)

			// A closed pool closes the replacement instead of caching it.
			if tt.name == "close" {
				assert.Equal(t, pool.order.count, 0)
				assert.Equal(t, len(pool.entries), 0)
				return
			}
			assert.Equal(t, pool.order.count, 1)
			assert.Equal(t, pool.entries["key"].count, 1)

			conn, ok := pool.Take("key")
			assert.That(t, ok)
			assert.Equal(t, conn, Conn(replacement))
			assert.Equal(t, len(pool.entries), 0)
		})
	}
}

// TestPool_KeyCapacity checks that per-key capacity limits are enforced.
func TestPool_KeyCapacity(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	closed := make(chan string, 2)
	pool := New[string, Conn](Options{KeyCapacity: 1})
	defer func() { _ = pool.Close() }()

	useConn(ctx, pool, closed, "key0")
	assert.Equal(t, len(closed), 0)

	useConn(ctx, pool, closed, "key1")
	assert.Equal(t, len(closed), 0)

	// get two concurrent streams so that we force two underlying dials
	// causing one to be evicted when it is closed.
	conn := getConn(ctx, pool, closed, "key0")
	stream1, _ := conn.NewStream(ctx, "", nil)
	stream2, _ := conn.NewStream(ctx, "", nil)

	_ = stream1.Close()
	<-stream1.Context().Done()
	_ = stream2.Close()
	<-stream2.Context().Done()

	assert.Equal(t, len(closed), 1)
	assert.Equal(t, <-closed, "key0")
}

// TestPool_KeyCapacity_Negative checks that negative per-key capacities cache nothing.
func TestPool_KeyCapacity_Negative(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	closed := make(chan string, 1)
	pool := New[string, Conn](Options{KeyCapacity: -1})
	defer func() { _ = pool.Close() }()

	useConn(ctx, pool, closed, "key0")
	assert.Equal(t, len(closed), 1)
	assert.Equal(t, <-closed, "key0")
}

func TestPool_Blocked(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	closed := make(chan string, 2)
	unblocked := make(chan struct{})
	pool := New[string, Conn](Options{Capacity: 2})
	defer func() { _ = pool.Close() }()

	conn1Calls := 0
	conn1Dials := 0
	conn1 := pool.Get(ctx, "key", func(ctx context.Context, key string) (Conn, error) {
		conn1Dials++
		return &callbackConn{
			CloseFn:     func() error { closed <- "conn1"; return nil },
			UnblockedFn: func() <-chan struct{} { return unblocked },
			InvokeFn: func(ctx context.Context, rpc string, enc drpc.Encoding, in, out drpc.Message) error {
				conn1Calls++
				return nil
			},
		}, nil
	})

	conn2Calls := 0
	conn2Dials := 0
	conn2 := pool.Get(ctx, "key", func(ctx context.Context, key string) (Conn, error) {
		conn2Dials++
		return &callbackConn{
			CloseFn: func() error { closed <- "conn2"; return nil },
			InvokeFn: func(ctx context.Context, rpc string, enc drpc.Encoding, in, out drpc.Message) error {
				conn2Calls++
				return nil
			},
		}, nil
	})

	// place a blocked conn in the pool
	invoke(ctx, conn1)
	assert.Equal(t, conn1Calls, 1)
	assert.Equal(t, conn1Dials, 1)
	assert.Equal(t, conn2Calls, 0)
	assert.Equal(t, conn2Dials, 0)
	assert.Equal(t, len(closed), 0)

	// place another blocked conn in the pool
	invoke(ctx, conn1)
	assert.Equal(t, conn1Calls, 2)
	assert.Equal(t, conn1Dials, 2)
	assert.Equal(t, conn2Calls, 0)
	assert.Equal(t, conn2Dials, 0)
	assert.Equal(t, len(closed), 0)

	// invoking with conn2 should cause a conn1 to be evicted
	invoke(ctx, conn2)
	assert.Equal(t, conn1Calls, 2)
	assert.Equal(t, conn1Dials, 2)
	assert.Equal(t, conn2Calls, 1)
	assert.Equal(t, conn2Dials, 1)
	assert.Equal(t, len(closed), 1)
	assert.Equal(t, <-closed, "conn1")

	// unblock conn1
	close(unblocked)

	// since conn1 is the oldest, invoking with it should work
	invoke(ctx, conn1)
	assert.Equal(t, conn1Calls, 3)
	assert.Equal(t, conn1Dials, 2)
	assert.Equal(t, conn2Calls, 1)
	assert.Equal(t, conn2Dials, 1)
	assert.Equal(t, len(closed), 0)
}

func TestPool_MultipleCachedReuse(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	pool := New[string, Conn](Options{KeyCapacity: 2})
	defer func() { _ = pool.Close() }()

	closeStream := func(st drpc.Stream) { _ = st.Close(); <-st.Context().Done() }
	closedConns := make(map[int]bool)
	dials := 0
	conn := pool.Get(ctx, "key", func(ctx context.Context, key string) (Conn, error) {
		d := dials
		dials++
		return &callbackConn{
			ClosedFn: func() <-chan struct{} {
				if closedConns[d] {
					return closedCh
				}
				return nil
			},
		}, nil
	})

	// start two concurrent streams
	st1, err := conn.NewStream(ctx, "rpc", nil)
	assert.NoError(t, err)
	defer closeStream(st1)

	st2, err := conn.NewStream(ctx, "rpc", nil)
	assert.NoError(t, err)
	defer closeStream(st2)

	// ensure we dialed twice
	assert.Equal(t, dials, 2)

	// put both the dialed connections back into the pool
	closeStream(st1)
	closeStream(st2)

	// cause the first connection to be considered dead
	closedConns[0] = true

	// start a new stream
	st3, err := conn.NewStream(ctx, "rpc", nil)
	assert.NoError(t, err)
	defer closeStream(st3)

	// the new stream should have reused the second connection
	assert.Equal(t, dials, 2)

	// start a new concurrent stream
	st4, err := conn.NewStream(ctx, "rpc", nil)
	assert.NoError(t, err)
	defer closeStream(st4)

	// there should have been no free streams left
	assert.Equal(t, dials, 3)
}

func TestPool_StreamContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := drpctest.NewTracker(t)
		defer ctx.Close()

		pool := New[string, Conn](Options{Capacity: 1})
		uc := &callbackConn{NewStreamFn: func(ctx context.Context, _ string, _ drpc.Encoding) (drpc.Stream, error) {
			return newCallbackStream(ctx), nil
		}}
		conn := pool.Get(ctx, "key", func(ctx context.Context, key string) (Conn, error) { return uc, nil })

		type key struct{}
		stream, err := conn.NewStream(context.WithValue(ctx, key{}, "bar"), "", nil)
		assert.NoError(t, err)
		sctx := stream.Context()

		assert.Equal(t, sctx.Value(key{}), "bar")
		deadline, ok := ctx.Deadline()
		got, hasDeadline := sctx.Deadline()
		assert.Equal(t, hasDeadline, ok)
		assert.Equal(t, got, deadline)
		assert.NoError(t, sctx.Err())

		// The nested manager watches the pooled stream for cancellation.
		client, server := net.Pipe()
		defer func() { _ = server.Close() }()
		nested := drpcconn.New(client)
		defer func() { _ = nested.Close() }()
		child, err := nested.NewStream(sctx, "nested", nil)
		assert.NoError(t, err)

		assert.NoError(t, stream.Close())
		<-sctx.Done()
		assert.NoError(t, ctx.Err())
		assert.Equal(t, sctx.Err(), context.Canceled)
		<-child.Context().Done()
		assert.Equal(t, child.Context().Err(), context.Canceled)
	})
}

func BenchmarkPool(b *testing.B) {
	ctx := drpctest.NewTracker(b)
	defer ctx.Close()

	const capacity = 1000

	pool := New[string, Conn](Options{Capacity: capacity})
	uc := new(callbackConn)
	conn := pool.Get(ctx, "key", func(ctx context.Context, key string) (Conn, error) { return uc, nil })

	var streams []drpc.Stream
	for range capacity {
		stream, _ := conn.NewStream(ctx, "", nil)
		streams = append(streams, stream)
	}
	for _, stream := range streams {
		_ = stream.Close()
	}

	b.ReportAllocs()
	for b.Loop() {
		invoke(ctx, conn)
	}
}

func TestPool_CallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithTimeout(t.Context(), 0)
		defer cancel()
		type key struct{}
		parent = context.WithValue(parent, key{}, "caller")
		stream := pooledStream(parent, t, func(context.Context) drpc.Stream { return newCallbackStream(t.Context()) })
		ctx := stream.Context()
		deadline, _ := parent.Deadline()
		got, ok := ctx.Deadline()
		assert.True(t, ok)
		assert.Equal(t, got, deadline)
		assert.Equal(t, ctx.Value(key{}), "caller")
		assert.Nil(t, context.Cause(ctx))
		child, stop := context.WithCancel(ctx)
		defer stop()
		assert.NoError(t, stream.Close())
		<-ctx.Done()
		assert.Equal(t, ctx.Err(), context.DeadlineExceeded)
		assert.Equal(t, context.Cause(ctx), ctx.Err())

		<-child.Done()
		assert.Equal(t, child.Err(), context.DeadlineExceeded)
		assert.Equal(t, context.Cause(child), child.Err())
	})
}

// privateCaller hides its values, including its cancellation state.
type privateCaller struct{ context.Context }

func (privateCaller) Value(any) any { return nil }

// TestPool_StreamCompletion checks the error and cause a pooled stream
// reports for each way its caller and inner stream can end.
func TestPool_StreamCompletion(t *testing.T) {
	cancelCause := func(cause error) func(t *testing.T) (context.Context, func()) {
		return func(t *testing.T) (context.Context, func()) {
			ctx, cancel := context.WithCancelCause(t.Context())
			return ctx, func() { cancel(cause) }
		}
	}
	expired := func(t *testing.T) (context.Context, func()) {
		ctx, cancel := context.WithTimeout(t.Context(), 0)
		t.Cleanup(cancel)
		return ctx, func() {}
	}
	// independent opens a stream that ignores its caller and ends with cause.
	independent := func(t *testing.T, cause error) func(context.Context) drpc.Stream {
		ctx, cancel := context.WithCancelCause(t.Context())
		if cause != nil {
			cancel(cause)
		}
		return func(context.Context) drpc.Stream {
			st := newCallbackStream(ctx)
			st.cancel = func() { cancel(nil) }
			return st
		}
	}
	wrapped := fmt.Errorf("inner: %w", context.Canceled)
	for _, tt := range []struct {
		name   string
		caller func(t *testing.T) (context.Context, func())
		open   func(t *testing.T) func(context.Context) drpc.Stream
		// closeFirst closes the stream and waits for it before canceling.
		closeFirst bool
		err, cause error
	}{
		{
			name:   "CallerCause",
			caller: cancelCause(io.ErrUnexpectedEOF),
			open: func(*testing.T) func(context.Context) drpc.Stream {
				return func(ctx context.Context) drpc.Stream { return newCallbackStream(ctx) }
			},
			err: context.Canceled, cause: io.ErrUnexpectedEOF,
		},
		{
			name:   "NativeCallerCause",
			caller: cancelCause(io.ErrClosedPipe),
			open:   func(*testing.T) func(context.Context) drpc.Stream { return localStream },
			err:    context.Canceled, cause: io.ErrClosedPipe,
		},
		{
			name:       "NativeCloseBeforeCancel",
			caller:     cancelCause(io.ErrUnexpectedEOF),
			open:       func(*testing.T) func(context.Context) drpc.Stream { return localStream },
			closeFirst: true,
			err:        context.Canceled, cause: context.Canceled,
		},
		{
			name: "NestedNative",
			caller: func(t *testing.T) (context.Context, func()) {
				parent, cancel := context.WithCancelCause(t.Context())
				outer := pooledStream(parent, t, localStream)
				return outer.Context(), func() { cancel(io.ErrClosedPipe); _ = outer.Close(); <-outer.Context().Done() }
			},
			open: func(*testing.T) func(context.Context) drpc.Stream { return localStream },
			err:  context.Canceled, cause: io.ErrClosedPipe,
		},
		{
			name:   "DoublePooled",
			caller: cancelCause(io.ErrClosedPipe),
			open: func(t *testing.T) func(context.Context) drpc.Stream {
				return func(ctx context.Context) drpc.Stream { return pooledStream(ctx, t, localStream) }
			},
			err: context.Canceled, cause: io.ErrClosedPipe,
		},
		{
			name: "PrivateCancellation",
			caller: func(t *testing.T) (context.Context, func()) {
				ctx, cancel := context.WithCancel(t.Context())
				return privateCaller{ctx}, cancel
			},
			open: func(*testing.T) func(context.Context) drpc.Stream { return localStream },
			err:  context.Canceled, cause: context.Canceled,
		},
		{
			name: "PrivateDeadline",
			caller: func(t *testing.T) (context.Context, func()) {
				ctx, cancel := expired(t)
				return privateCaller{ctx}, cancel
			},
			open: func(*testing.T) func(context.Context) drpc.Stream { return localStream },
			err:  context.DeadlineExceeded, cause: context.DeadlineExceeded,
		},
		{
			name:   "NativeCallerDeadline",
			caller: expired,
			open:   func(*testing.T) func(context.Context) drpc.Stream { return localStream },
			err:    context.DeadlineExceeded, cause: context.DeadlineExceeded,
		},
		{
			name:   "IndependentCancellation",
			caller: cancelCause(io.ErrUnexpectedEOF),
			open:   func(t *testing.T) func(context.Context) drpc.Stream { return independent(t, io.ErrClosedPipe) },
			err:    context.Canceled, cause: io.ErrClosedPipe,
		},
		{
			name:   "IndependentClose",
			caller: cancelCause(io.ErrClosedPipe),
			open:   func(t *testing.T) func(context.Context) drpc.Stream { return independent(t, nil) },
			err:    context.Canceled, cause: context.Canceled,
		},
		{
			name: "StreamDeadline",
			caller: func(t *testing.T) (context.Context, func()) {
				return t.Context(), func() {}
			},
			open: func(t *testing.T) func(context.Context) drpc.Stream {
				inner, _ := expired(t)
				return func(context.Context) drpc.Stream { return newCallbackStream(inner) }
			},
			err: context.DeadlineExceeded, cause: context.DeadlineExceeded,
		},
		{
			name:   "IndependentCauseWithCallerDeadline",
			caller: expired,
			open:   func(t *testing.T) func(context.Context) drpc.Stream { return independent(t, wrapped) },
			err:    context.Canceled, cause: wrapped,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				caller, cancel := tt.caller(t)
				st := pooledStream(caller, t, tt.open(t))
				if tt.closeFirst {
					_ = st.Close()
					<-st.Context().Done()
					cancel()
				} else {
					cancel()
					_ = st.Close()
				}
				<-st.Context().Done()
				assert.Equal(t, st.Context().Err(), tt.err)
				assert.Equal(t, context.Cause(st.Context()), tt.cause)
			})
		})
	}
}

type countingContext struct {
	context.Context
	values, deadlines int
}

func (c *countingContext) Value(key any) any {
	c.values++
	return c.Context.Value(key)
}

func (c *countingContext) Deadline() (time.Time, bool) {
	c.deadlines++
	return c.Context.Deadline()
}

func TestPool_NestedStreamContexts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := &countingContext{Context: t.Context()}
		var ctx context.Context = root
		var streams []drpc.Stream
		for range 12 {
			st := pooledStream(ctx, t, localStream)
			streams = append(streams, st)
			ctx = st.Context()
		}
		root.values, root.deadlines = 0, 0
		assert.Nil(t, ctx.Value(struct{}{}))
		_, _ = ctx.Deadline()
		// Each level forwards the lookup once instead of searching both of
		// its parents.
		assert.That(t, root.values <= 1)
		assert.That(t, root.deadlines <= 1)
		for _, st := range streams {
			assert.NoError(t, st.Close())
		}
		synctest.Wait()
	})
}

func BenchmarkPool_NewStream(b *testing.B) {
	pool := New[string, Conn](Options{})
	defer func() { _ = pool.Close() }()
	uc := &callbackConn{NewStreamFn: func(ctx context.Context, _ string, _ drpc.Encoding) (drpc.Stream, error) {
		return localStream(ctx), nil
	}}
	conn := pool.Get(b.Context(), "key", func(context.Context, string) (Conn, error) { return uc, nil })
	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()
	for name, ctx := range map[string]context.Context{"Background": context.Background(), "Cancelable": ctx} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				st, err := conn.NewStream(ctx, "rpc", nil)
				if err != nil {
					b.Fatal(err)
				}
				_ = st.Close()
				<-st.Context().Done()
			}
		})
	}
}

// A stream that finishes after Close must not put its connection back.
func TestPool_PutAfterClose(t *testing.T) {
	pool := New[string, Conn](Options{})
	var closes int
	uc := &callbackConn{CloseFn: func() error { closes++; return nil }}
	assert.NoError(t, pool.Close())
	pool.Put("key", uc)
	assert.Equal(t, closes, 1)
	_, ok := pool.Take("key")
	assert.False(t, ok)
}
