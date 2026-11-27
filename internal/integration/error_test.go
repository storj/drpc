// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package integration

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/zeebo/assert"

	"storj.io/drpc"
	"storj.io/drpc/drpcerr"
	"storj.io/drpc/drpctest"
)

func TestError(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	cli, close := createConnection(t, standardImpl)
	defer close()

	for i := int64(2); i < 20; i++ {
		out, err := cli.Method1(ctx, in(i))
		assert.Nil(t, out)
		assert.Error(t, err)
		assert.Equal(t, drpcerr.Code(err), i)
	}
}

func TestError_Context(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	cli, close := createConnection(t, impl{
		Method1Fn: func(ctx context.Context, in *In) (*Out, error) {
			return nil, [...]error{
				context.Canceled,
				context.DeadlineExceeded,
			}[in.In%2]
		},
	})
	defer close()

	for i := int64(2); i < 20; i++ {
		out, err := cli.Method1(ctx, in(i))
		assert.Nil(t, out)
		assert.Error(t, err)
		assert.That(t, strings.Contains(err.Error(), "context"))
	}
}

func TestError_UnitaryNilResponse(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	cli, close := createConnection(t, impl{
		Method1Fn: func(ctx context.Context, in *In) (*Out, error) {
			return nil, nil
		},
	})
	defer close()

	out, err := cli.Method1(ctx, in(1))
	assert.Equal(t, err, io.EOF)
	assert.Nil(t, out)
}

func TestError_Message(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	cli, close := createConnection(t, impl{
		Method1Fn: func(ctx context.Context, in *In) (*Out, error) {
			return nil, errors.New("some unique error message")
		},
	})
	defer close()

	out, err := cli.Method1(ctx, in(1))
	assert.Nil(t, out)
	assert.Error(t, err)
	assert.Equal(t, err.Error(), "some unique error message")
}

func TestError_UnknownRPCLargeRequest(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	conn := createRawConnection(t, standardImpl, ctx)
	defer func() { _ = conn.Close() }()

	// the request is larger than the writer buffer, so the invoke reaches the
	// server, which fails the stream while the client is still writing.
	err := conn.Invoke(ctx, "/unknown", Encoding, &In{Data: data(10 << 20)}, new(Out))
	assert.Error(t, err)
	assert.That(t, strings.Contains(err.Error(), "unknown rpc"))
}

type failMarshalEncoding struct{}

func (failMarshalEncoding) Marshal(drpc.Message) ([]byte, error) {
	return nil, errors.New("marshal failed")
}

func (failMarshalEncoding) Unmarshal(buf []byte, msg drpc.Message) error {
	return Encoding.Unmarshal(buf, msg)
}

func TestError_MarshalKeepsConn(t *testing.T) {
	ctx := drpctest.NewTracker(t)
	defer ctx.Close()

	conn := createRawConnection(t, standardImpl, ctx)
	defer func() { _ = conn.Close() }()

	// the request fails to marshal after the stream is created, so the stream
	// is closed without ever being invoked.
	err := conn.Invoke(ctx, "/service.Service/Method1", failMarshalEncoding{}, in(1), new(Out))
	assert.Error(t, err)

	// a close for a stream the server never saw would leave it waiting for
	// that stream, so this rpc would hang.
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	out, err := NewDRPCServiceClient(conn).Method1(tctx, in(1))
	assert.NoError(t, err)
	assert.Equal(t, out.Out, 1)
}
