// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcmanager

import (
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/zeebo/assert"

	"storj.io/drpc/drpcwire"
)

// newInvokeServer returns the server end of a pipe and a channel for sending
// it stream IDs to invoke.
func newInvokeServer(t *testing.T) (*Manager, chan<- uint64) {
	cconn, sconn := net.Pipe()
	man := New(sconn)
	invoke, done := make(chan uint64), make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, cconn) }()
	go func() {
		wr := drpcwire.NewWriter(cconn, 0)
		for {
			select {
			case sid := <-invoke:
				_ = wr.WritePacket(drpcwire.Packet{ID: drpcwire.ID{Stream: sid, Message: 1}, Kind: drpcwire.KindInvoke, Data: []byte("rpc")})
				_ = wr.Flush()
			case <-done:
				return
			}
		}
	}()
	// A sender blocked after a failure must not panic on a closed channel.
	t.Cleanup(func() {
		close(done)
		_ = man.Close()
		_ = cconn.Close()
	})
	return man, invoke
}

// A second invoke must cancel the first stream even if it arrives before the
// first stream is published.
func TestServerStreamCanceledByNextInvoke(t *testing.T) {
	for i := range 100 {
		t.Run(fmt.Sprint(i), func(t *testing.T) { testServerStreamCanceledByNextInvoke(t) })
	}
}

func testServerStreamCanceledByNextInvoke(t *testing.T) {
	{
		man, invoke := newInvokeServer(t)
		go func() { invoke <- 1; invoke <- 2 }()

		first, _, err := man.NewServerStream(t.Context())
		assert.NoError(t, err)

		recv := make(chan error, 1)
		go func() { _, err := first.RawRecv(); recv <- err }()
		select {
		case err := <-recv:
			assert.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("the first stream was not canceled")
		}

		second, _, err := man.NewServerStream(t.Context())
		assert.NoError(t, err)
		assert.Equal(t, second.ID(), uint64(2))
	}
}
