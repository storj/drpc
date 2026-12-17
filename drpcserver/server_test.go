// Copyright (C) 2022 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcserver

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/zeebo/assert"

	"storj.io/drpc/drpctest"
)

func init() { temporarySleep = 0 }

func TestServerTemporarySleep(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	calls := 0
	l := listener(func() (net.Conn, error) {
		calls++
		switch calls {
		case 1:
		case 2:
			ctx.Cancel()
		default:
			panic("spinning on temporary error")
		}

		return nil, new(temporaryError)
	})

	assert.NoError(t, New(nil).Serve(ctx, l))
}

type listener func() (net.Conn, error)

func (l listener) Accept() (net.Conn, error) { return l() }
func (l listener) Close() error              { return nil }
func (l listener) Addr() net.Addr            { return nil }

type temporaryError struct{}

func (temporaryError) Error() string   { return "temporary error" }
func (temporaryError) Timeout() bool   { return false }
func (temporaryError) Temporary() bool { return true }

// A client can't make the server keep stats for unbounded rpc names.
func TestServer_StatsBounded(t *testing.T) {
	srv := NewWithOptions(nil, Options{CollectStats: true})
	for i := range maxStatsRPCs + 10 {
		srv.getStats(fmt.Sprint(i))
	}
	assert.Equal(t, len(srv.Stats()), maxStatsRPCs+1)
}

// Long names share the overflow entry, so a client can't pin large keys.
func TestServer_StatsLongName(t *testing.T) {
	srv := NewWithOptions(nil, Options{CollectStats: true})
	srv.getStats(strings.Repeat("x", maxStatsRPCLen))
	srv.getStats(strings.Repeat("y", maxStatsRPCLen+1))
	stats := srv.Stats()
	assert.Equal(t, len(stats), 2)
	_, ok := stats[""]
	assert.That(t, ok)
}
