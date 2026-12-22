// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcmanager

import (
	"net"
	"testing"
	"testing/synctest"

	"github.com/zeebo/assert"

	"storj.io/drpc"
	"storj.io/drpc/drpcwire"
)

// A peer that invokes on a client connection is broken. Don't decode or
// queue its requests.
func TestClientRejectsInvoke(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		defer func() { _ = b.Close() }()
		m := New(a)
		defer func() { _ = m.Close() }()
		st, err := m.NewClientStream(t.Context(), "rpc")
		assert.NoError(t, err)
		assert.NoError(t, st.Close())

		wr := drpcwire.NewWriter(b, 0)
		assert.NoError(t, wr.WritePacket(drpcwire.Packet{ID: drpcwire.ID{Stream: 5, Message: 1}, Kind: drpcwire.KindInvoke, Data: []byte("rpc")}))
		assert.NoError(t, wr.Flush())
		synctest.Wait()
		if !closed(m.Closed()) {
			t.Fatal("client accepted an invoke")
		}
		assert.That(t, drpc.ProtocolError.Has(m.sigs.term.Err()))
	})
}
