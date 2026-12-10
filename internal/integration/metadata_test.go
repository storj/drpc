// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package integration

import (
	"context"
	"testing"

	"github.com/zeebo/assert"

	"storj.io/drpc/drpcmetadata"
	"storj.io/drpc/drpctest"
)

func TestMetadata(t *testing.T) { forEachSetup(t, testMetadata) }

func testMetadata(t *testing.T, cfg setup) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	cli, close := cfg.connection(t, impl{
		Method1Fn: func(ctx context.Context, in *In) (*Out, error) {
			md, ok := drpcmetadata.Get(ctx)
			if !ok {
				return &Out{}, nil
			}
			return &Out{Out: int64(len(md)), Data: []byte(md["trace-id"] + md["user"])}, nil
		},
	})
	defer close()

	for range 3 {
		out, err := cli.Method1(drpcmetadata.AddPairs(ctx, map[string]string{
			"trace-id": "0123456789abcdef",
			"user":     "someone",
		}), in(1))
		assert.NoError(t, err)
		assert.Equal(t, out.Out, 2)
		assert.Equal(t, string(out.Data), "0123456789abcdefsomeone")

		// Metadata must not leak into the next call.
		out, err = cli.Method1(ctx, in(1))
		assert.NoError(t, err)
		assert.Equal(t, out.Out, 0)
	}
}
