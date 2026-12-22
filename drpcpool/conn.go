// Copyright (C) 2022 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcpool

import (
	"context"
	"errors"
	"time"

	"github.com/zeebo/errs"

	"storj.io/drpc"
	"storj.io/drpc/drpcsignal"
)

// Conn is the type of connections that can be managed by the pool. Connections need to provide an
// Unblocked function that can be used by the pool to skip connections that are still blocked on
// canceling the last RPC.
type Conn interface {
	drpc.Conn

	// Unblocked returns a channel that is closed when the conn is available for an Invoke or
	// NewStream call.
	Unblocked() <-chan struct{}
}

// poolConn is a wrapper that asks a Pool for an underlying conn when necessary.
type poolConn[K comparable, V Conn] struct {
	done drpcsignal.Chan
	key  K
	pool *Pool[K, V]
	dial func(context.Context, K) (V, error)
}

// Close sets the poolConn to be in a closed state, inhibiting subsequent Invoke or NewStream calls.
func (p *poolConn[K, V]) Close() error {
	p.done.Close()
	return nil
}

// Closed returns a channel that is closed after calls to Invoke and NewStream are inhibited.
func (p *poolConn[K, V]) Closed() <-chan struct{} {
	return p.done.Get()
}

// Unblocked returns a channel that is closed when calls to Invoke and NewStream are not inhibited
// by a previous cancel. For this conn, previous cancels are always internally handled by the pool,
// so it is always unblocked.
func (p *poolConn[K, V]) Unblocked() <-chan struct{} { return closedCh }

// Invoke grabs a temporary connection from the Pool, calls Invoke on that, and replaces the
// connection into the pool after.
func (p *poolConn[K, V]) Invoke(ctx context.Context, rpc string, enc drpc.Encoding, in drpc.Message, out drpc.Message) (err error) {
	if closed(p.done.Get()) {
		return errs.New("connection closed")
	}

	conn, ok := p.pool.Take(p.key)
	if !ok {
		conn, err = p.dial(ctx, p.key)
		if err != nil {
			return err
		}
	}
	defer p.pool.Put(p.key, conn)

	return conn.Invoke(ctx, rpc, enc, in, out)
}

// NewStream grabs a temporary connection from the Pool, calls NewStream on that, and returns that
// stream after setting up a goroutine to return the connection to the Pool after the stream is
// done. The stream is wrapped so that the returned stream's done channel is only closed after the
// underlying connection has been returned to the pool, allowing callers to be sure that a
// connection will be reused if possible.
func (p *poolConn[K, V]) NewStream(ctx context.Context, rpc string, enc drpc.Encoding) (_ drpc.Stream, err error) {
	if closed(p.done.Get()) {
		return nil, errs.New("connection closed")
	}

	conn, ok := p.pool.Take(p.key)
	if !ok {
		conn, err = p.dial(ctx, p.key)
		if err != nil {
			return nil, err
		}
	}

	stream, err := conn.NewStream(ctx, rpc, enc)
	if err != nil {
		p.pool.Put(p.key, conn)
		return nil, err
	}

	// The wrapper context closes Done only after the connection is back in
	// the pool, so callers can wait on it before issuing the next rpc. It
	// takes its values from ctx and holds the stream's cause in a context
	// that ctx cannot cancel.
	inner := stream.Context()
	sw := &streamWrapper{Stream: stream}
	cause, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	sw.ctx.Context = cause
	sw.ctx.deadline, sw.ctx.hasDeadline = inner.Deadline()
	if d, ok := ctx.Deadline(); ok && (!sw.ctx.hasDeadline || d.Before(sw.ctx.deadline)) {
		sw.ctx.deadline, sw.ctx.hasDeadline = d, true
	}
	go func() {
		<-inner.Done()
		// The caller's Err and Value may be called after its Done closes;
		// see drpc.Conn.
		err, why := inner.Err(), context.Cause(inner)
		// A stream ended by ctx's deadline reports it.
		if closed(ctx.Done()) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if c := context.Cause(ctx); why == c || why == context.Canceled { //nolint:err113,errorlint // a plain cancel only
				err, why = ctx.Err(), c
			}
		}
		sw.ctx.err = err
		p.pool.Put(p.key, conn)
		cancel(why)
		sw.ctx.done.Close()
	}()
	return sw, nil
}

type streamWrapper struct {
	drpc.Stream
	ctx streamWrapperContext
}

func (s *streamWrapper) Context() context.Context { return &s.ctx }

type streamWrapperContext struct {
	context.Context // values and cause
	deadline        time.Time
	hasDeadline     bool
	done            drpcsignal.Chan
	err             error // published by closing done
}

func (s *streamWrapperContext) Deadline() (time.Time, bool) { return s.deadline, s.hasDeadline }
func (s *streamWrapperContext) Done() <-chan struct{}       { return s.done.Get() }

func (s *streamWrapperContext) Err() error {
	if !closed(s.Done()) {
		return nil
	}
	return s.err
}
