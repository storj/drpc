// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcconn

import (
	"context"
	"errors"
	"io"
	"sync"
	"unsafe"

	"github.com/zeebo/errs"

	"storj.io/drpc"
	"storj.io/drpc/drpcenc"
	"storj.io/drpc/drpcmanager"
	"storj.io/drpc/drpcmetadata"
	"storj.io/drpc/drpcstats"
	"storj.io/drpc/drpcstream"
	"storj.io/drpc/drpcwire"
	"storj.io/drpc/internal/drpcbuf"
	"storj.io/drpc/internal/drpcopts"
)

// Options controls configuration settings for a conn.
type Options struct {
	// Manager controls the options we pass to the manager of this conn.
	Manager drpcmanager.Options

	// CollectStats controls whether the server should collect stats on the
	// rpcs it creates.
	CollectStats bool
}

// Conn is a drpc client connection.
type Conn struct {
	tr     drpc.Transport
	man    *drpcmanager.Manager
	mu     sync.Mutex
	wbuf   []byte
	mbuf   []byte // encoded metadata for Invoke
	maxBuf int    // largest wbuf to retain; 0 is unlimited

	stats map[string]*drpcstats.Stats
}

var _ drpc.Conn = (*Conn)(nil)

// maxMetadataBuf limits how much metadata storage Invoke retains between
// calls.
const maxMetadataBuf = 4 << 10

// New returns a conn that uses the transport for reads and writes.
func New(tr drpc.Transport) *Conn { return NewWithOptions(tr, Options{}) }

// NewWithOptions returns a conn that uses the transport for reads and writes.
// The Options control details of how the conn operates.
func NewWithOptions(tr drpc.Transport, opts Options) *Conn {
	c := &Conn{
		tr:     tr,
		maxBuf: opts.Manager.Stream.MaximumBufferSize,
	}

	if opts.CollectStats {
		drpcopts.SetManagerStatsCB(&opts.Manager.Internal, c.getStats)
		c.stats = make(map[string]*drpcstats.Stats)
	}

	c.man = drpcmanager.NewWithOptions(tr, opts.Manager)

	return c
}

// Stats returns the collected stats grouped by rpc.
func (c *Conn) Stats() map[string]drpcstats.Stats {
	c.mu.Lock()
	defer c.mu.Unlock()

	stats := make(map[string]drpcstats.Stats, len(c.stats))
	for k, v := range c.stats {
		stats[k] = v.AtomicClone()
	}
	return stats
}

// getStats returns the drpcopts.Stats struct for the given rpc.
func (c *Conn) getStats(rpc string) *drpcstats.Stats {
	c.mu.Lock()
	defer c.mu.Unlock()

	stats := c.stats[rpc]
	if stats == nil {
		stats = new(drpcstats.Stats)
		c.stats[rpc] = stats
	}
	return stats
}

// Transport returns the transport the conn is using.
func (c *Conn) Transport() drpc.Transport { return c.tr }

// Closed returns a channel that is closed once the connection is closed.
func (c *Conn) Closed() <-chan struct{} { return c.man.Closed() }

// Unblocked returns a channel that is closed once the connection is no longer
// blocked by a previously canceled Invoke or NewStream call. It should not
// be called concurrently with Invoke or NewStream.
func (c *Conn) Unblocked() <-chan struct{} { return c.man.Unblocked() }

// Close closes the connection.
func (c *Conn) Close() (err error) { return c.man.Close() }

// Invoke issues the rpc on the transport serializing in, waits for a response, and
// deserializes it into out. Only one Invoke or Stream may be open at a time.
func (c *Conn) Invoke(ctx context.Context, rpc string, enc drpc.Encoding, in, out drpc.Message) (err error) {
	stream, err := c.man.NewClientStream(ctx, rpc)
	if err != nil {
		return err
	}
	defer func() { err = errs.Combine(err, stream.Close()) }()

	md, hasMetadata := drpcmetadata.Get(ctx)

	// A stream can close asynchronously and let the next Invoke start while
	// this call still uses both buffers.
	c.mu.Lock()
	defer c.mu.Unlock()

	var metadata []byte
	if hasMetadata {
		metadata, err = drpcmetadata.Encode(c.mbuf[:0], md)
		if err != nil {
			return err
		}
		// Avoid retaining a large buffer for the life of the connection.
		if cap(metadata) <= maxMetadataBuf {
			c.mbuf = metadata
		}
	}

	data, err := drpcenc.MarshalAppend(in, enc, c.wbuf[:0])
	if err != nil {
		return err
	}

	// data may alias in. Only reuse our own storage on the next call.
	if drpcbuf.Reusable(in, data, c.maxBuf) {
		c.wbuf = data[:0]
	}
	if err := c.doInvoke(stream, enc, rpc, data, metadata, out); err != nil {
		return err
	}
	return nil
}

func (c *Conn) doInvoke(stream *drpcstream.Stream, enc drpc.Encoding, rpc string, data []byte, metadata []byte, out drpc.Message) (err error) {
	if err := c.doInvokeSend(stream, rpc, data, metadata); err != nil {
		// io.EOF means the remote terminated the stream before reading the whole
		// request, so receive to report its error instead.
		if errors.Is(err, io.EOF) {
			if rerr := stream.MsgRecv(out, enc); rerr != nil {
				return rerr
			}
		}
		return err
	}
	return stream.MsgRecv(out, enc)
}

func (c *Conn) doInvokeSend(stream *drpcstream.Stream, rpc string, data []byte, metadata []byte) (err error) {
	if err := writeInvoke(stream, rpc, metadata); err != nil {
		return err
	}
	if err := stream.RawWrite(drpcwire.KindMessage, data); err != nil {
		return err
	}
	return stream.CloseSend()
}

// NewStream begins a streaming rpc on the connection. Only one Invoke or Stream may
// be open at a time.
func (c *Conn) NewStream(ctx context.Context, rpc string, enc drpc.Encoding) (_ drpc.Stream, err error) {
	var metadata []byte
	if md, ok := drpcmetadata.Get(ctx); ok {
		metadata, err = drpcmetadata.Encode(metadata, md)
		if err != nil {
			return nil, err
		}
	}

	stream, err := c.man.NewClientStream(ctx, rpc)
	if err != nil {
		return nil, err
	}

	if err := writeInvoke(stream, rpc, metadata); err != nil {
		return nil, errs.Combine(err, stream.Close())
	}

	return stream, nil
}

func writeInvoke(stream *drpcstream.Stream, rpc string, metadata []byte) error {
	if len(metadata) > 0 {
		if err := stream.RawWrite(drpcwire.KindInvokeMetadata, metadata); err != nil {
			return err
		}
	}
	return stream.RawWrite(drpcwire.KindInvoke, stringBytes(rpc))
}

// stringBytes gives the writer a read-only view of s. Converting with
// []byte(s) would allocate because the transport receives the slice: one
// allocation per Invoke and NewStream. io.Writer forbids modifying it.
func stringBytes(s string) []byte {
	return unsafe.Slice(unsafe.StringData(s), len(s))
}
