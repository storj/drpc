// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcmanager

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/zeebo/assert"

	"storj.io/drpc/drpcmetadata"
	"storj.io/drpc/drpcstats"
	"storj.io/drpc/drpcwire"
	"storj.io/drpc/internal/drpcopts"
)

func TestMetadataAcrossUnknownControl(t *testing.T) {
	for _, sid := range []uint64{1, 2} {
		client, server := net.Pipe()
		m := New(server)
		meta, err := drpcmetadata.Encode(nil, map[string]string{"key": "value"})
		assert.NoError(t, err)
		wr := drpcwire.NewWriter(client, 0)
		assert.NoError(t, wr.WritePacket(drpcwire.Packet{ID: drpcwire.ID{Stream: 1, Message: 1}, Kind: drpcwire.KindInvokeMetadata, Data: meta}))
		assert.NoError(t, wr.WritePacket(drpcwire.Packet{ID: drpcwire.ID{Stream: 1, Message: 2}, Kind: 63, Control: true}))
		assert.NoError(t, wr.WritePacket(drpcwire.Packet{ID: drpcwire.ID{Stream: sid, Message: 3}, Kind: drpcwire.KindInvoke, Data: []byte("rpc")}))
		assert.NoError(t, wr.Flush())
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		st, rpc, err := m.NewServerStream(ctx)
		_ = client.Close()
		_ = m.Close()
		cancel()
		assert.NoError(t, err)
		assert.Equal(t, rpc, "rpc")
		_, ok := drpcmetadata.Get(st.Context())
		assert.Equal(t, ok, sid == 1)
	}
}

func TestActiveStreamCountsUnknownControl(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = server.Close() }()
	var stats drpcstats.Stats
	var opts Options
	drpcopts.SetManagerStatsCB(&opts.Internal, func(string) *drpcstats.Stats { return &stats })
	m := NewWithOptions(client, opts)
	defer func() { _ = m.Close() }()
	st, err := m.NewClientStream(t.Context(), "rpc")
	assert.NoError(t, err)
	wr := drpcwire.NewWriter(server, 0)
	assert.NoError(t, wr.WritePacket(drpcwire.Packet{ID: drpcwire.ID{Stream: 1, Message: 1}, Kind: 63, Control: true, Data: []byte("hello")}))
	assert.NoError(t, wr.WritePacket(drpcwire.Packet{ID: drpcwire.ID{Stream: 1, Message: 2}, Kind: drpcwire.KindClose}))
	assert.NoError(t, wr.Flush())
	select {
	case <-st.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not see Close")
	}
	assert.Equal(t, stats.AtomicClone().Read, uint64(5))
}
