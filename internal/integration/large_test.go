// Copyright (C) 2021 Storj Labs, Inc.
// See LICENSE for copying information.

package integration

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/zeebo/assert"
	"github.com/zeebo/errs"

	"storj.io/drpc/drpctest"
)

func TestLarge(t *testing.T) { forEachSetup(t, testLarge) }

func testLarge(t *testing.T, cfg setup) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	//
	// define some test helpers
	//

	// Use different, reproducible sequences for each direction.
	rng := rand.New(rand.NewPCG(1, 2))
	var requests, responses [100]int64
	for i := range requests {
		requests[i] = int64(rng.IntN(4 << 15))
		responses[i] = int64(rng.IntN(4 << 15))
	}

	receiver := func(recv func() (any, error), want []int64, valid func(any, int64) bool) error {
		var got []any
		for {
			in, err := recv()
			if errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return err
			}
			got = append(got, in)
		}
		if len(got) != len(want) {
			return errs.New("received %d messages, want %d", len(got), len(want))
		}
		for i, v := range got {
			if !valid(v, want[i]) {
				return errs.New("invalid message %d, want size %d", i, want[i])
			}
		}
		return nil
	}

	sender := func(send func(n int64) error, sizes []int64) error {
		for _, n := range sizes {
			if err := send(n); err != nil {
				return err
			}
		}
		return nil
	}

	run := func(sizes, want []int64, send func(n int64) error, recv func() (any, error), valid func(any, int64) bool, close func() error) error {
		ch := make(chan error, 2)
		go func() { ch <- receiver(recv, want, valid) }()
		go func() { ch <- errs.Combine(sender(send, sizes), close()) }()
		return errs.Combine(<-ch, <-ch)
	}

	//
	// execute the actual test
	//

	serverDone := make(chan error, 1)
	cli, close := cfg.connection(t, &impl{
		Method4Fn: func(stream DRPCService_Method4Stream) error {
			err := run(responses[:], requests[:],
				func(n int64) error { return stream.Send(&Out{Out: n, Data: data(n)}) },
				func() (any, error) { return stream.Recv() },
				func(v any, n int64) bool { in := v.(*In); return in.In == n && bytes.Equal(in.Data, data(n)) },
				stream.CloseSend,
			)
			serverDone <- err
			return err
		},
	})
	defer close()

	stream, err := cli.Method4(ctx)
	assert.NoError(t, err)
	defer func() { assert.NoError(t, stream.Close()) }()

	assert.NoError(t, run(requests[:], responses[:],
		func(n int64) error { return stream.Send(&In{In: n, Data: data(n)}) },
		func() (any, error) { return stream.Recv() },
		func(v any, n int64) bool { out := v.(*Out); return out.Out == n && bytes.Equal(out.Data, data(n)) },
		stream.CloseSend,
	))
	assert.NoError(t, <-serverDone)
}
