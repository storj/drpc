// Copyright (C) 2021 Storj Labs, Inc.
// See LICENSE for copying information.

package grpccompat

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"

	"github.com/zeebo/assert"
	"google.golang.org/protobuf/proto"

	"storj.io/drpc/drpcconn"
	"storj.io/drpc/drpcmanager"
	"storj.io/drpc/drpcmetadata"
	"storj.io/drpc/drpcmux"
	"storj.io/drpc/drpcserver"
	"storj.io/drpc/drpcstream"
	"storj.io/drpc/drpctest"
)

// benchCtx has no Done channel. Using b.Context would include the cost of
// watching cancellation for every call.
var benchCtx = context.Background()

var benchmarkImpl = &serviceImpl{
	Method1Fn: func(ctx context.Context, in *In) (*Out, error) {
		return asOut(in), nil
	},

	Method2Fn: func(stream ServerMethod2Stream) error {
		var in *In
		for {
			cin, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return err
			}
			in = cin
		}
		return stream.SendAndClose(asOut(in))
	},

	Method3Fn: func(in *In, stream ServerMethod3Stream) error {
		out := asOut(in)
		out.Out = 1

		for range in.In {
			err := stream.Send(out)
			if err != nil {
				return err
			}
		}
		return nil
	},

	Method4Fn: func(stream ServerMethod4Stream) error {
		for {
			in, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return err
			}
			err = stream.Send(asOut(in))
			if err != nil {
				return err
			}
		}
	},
}

func benchmarkBoth(b *testing.B, fn func(b *testing.B, in *In, client Client)) {
	options := drpcmanager.Options{
		Stream: drpcstream.Options{
			ManualFlush: true,
		},
	}

	for _, size := range []struct {
		Name  string
		Value *In
	}{
		{"Small", &In{In: 5}},
		{"Med", &In{In: 1, Buf: make([]byte, 2<<10)}},
		{"Split", &In{In: 1, Buf: make([]byte, 60<<10)}},
		{"Large", &In{In: 1, Buf: make([]byte, 1<<20)}},
	} {

		b.Run(size.Name, func(b *testing.B) {
			b.Run("GRPC", func(b *testing.B) {
				conn, close := createGRPCConnection(b, benchmarkImpl.GRPC())
				defer close()
				fn(b, size.Value, grpcWrapper{conn})
			})
			b.Run("DRPC", func(b *testing.B) {
				conn, close := createDRPCConnectionWithOptions(b, benchmarkImpl.DRPC(), options)
				defer close()
				fn(b, size.Value, drpcWrapper{conn})
			})
			// Measure automatic flushing on the same pipe, then over
			// loopback TCP.
			b.Run("DRPCDefault", func(b *testing.B) {
				conn, close := createDRPCConnection(b, benchmarkImpl.DRPC())
				defer close()
				fn(b, size.Value, drpcWrapper{conn})
			})
			b.Run("DRPCTCP", func(b *testing.B) {
				conn, close := createDRPCConnectionTCP(b, benchmarkImpl.DRPC())
				defer close()
				fn(b, size.Value, drpcWrapper{conn})
			})
		})
	}
}

func BenchmarkUnitary(b *testing.B) {
	benchmarkBoth(b, func(b *testing.B, in *In, client Client) {
		ctx := benchCtx

		b.SetBytes(int64(proto.Size(in)))
		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			_, err := client.Method1(ctx, in)
			assert.NoError(b, err)
		}
	})
}

// BenchmarkUnitaryCancelable includes the per-stream cancellation watcher.
func BenchmarkUnitaryCancelable(b *testing.B) {
	conn, close := createDRPCConnection(b, benchmarkImpl.DRPC())
	defer close()
	client := drpcWrapper{conn}
	in := &In{In: 5}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		_, err := client.Method1(ctx, in)
		assert.NoError(b, err)
	}
}

// BenchmarkUnitaryMetadata adds one metadata packet to the small DRPCDefault
// call.
func BenchmarkUnitaryMetadata(b *testing.B) {
	conn, close := createDRPCConnection(b, benchmarkImpl.DRPC())
	defer close()
	client := drpcWrapper{conn}
	in := &In{In: 5}
	ctx := drpcmetadata.Add(benchCtx, "trace-id", "0123456789abcdef")

	b.ReportAllocs()
	for b.Loop() {
		_, err := client.Method1(ctx, in)
		assert.NoError(b, err)
	}
}

func BenchmarkInputStream(b *testing.B) {
	benchmarkBoth(b, func(b *testing.B, in *In, client Client) {
		ctx := benchCtx

		stream, err := client.Method2(ctx)
		assert.NoError(b, err)

		b.SetBytes(int64(proto.Size(in)))
		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			err = stream.Send(in)
			assert.NoError(b, err)
		}

		_, err = stream.CloseAndRecv()
		assert.NoError(b, err)
	})
}

func BenchmarkOutputStream(b *testing.B) {
	benchmarkBoth(b, func(b *testing.B, in *In, client Client) {
		ctx := benchCtx

		in.In = int64(b.N)
		stream, err := client.Method3(ctx, in)
		assert.NoError(b, err)

		b.ReportAllocs()
		b.ResetTimer()

		var out *Out
		for range b.N {
			out, err = stream.Recv()
			assert.NoError(b, err)
		}
		b.SetBytes(int64(proto.Size(out)))
	})
}

func BenchmarkBidirectionalStream(b *testing.B) {
	benchmarkBoth(b, func(b *testing.B, in *In, client Client) {
		ctx := benchCtx

		stream, err := client.Method4(ctx)
		assert.NoError(b, err)

		b.SetBytes(int64(proto.Size(in)))
		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			err = stream.Send(in)
			assert.NoError(b, err)

			_, err = stream.Recv()
			assert.NoError(b, err)
		}
	})
}

// createDRPCConnectionTCP runs a default DRPC server over loopback TCP.
func createDRPCConnectionTCP(b *testing.B, server DRPCServiceServer) (DRPCServiceClient, func()) {
	lis, err := new(net.ListenConfig).Listen(b.Context(), "tcp", "127.0.0.1:0")
	assert.NoError(b, err)
	defer func() { _ = lis.Close() }()

	ctx := drpctest.NewTracker(b)
	mux := drpcmux.New()
	assert.NoError(b, DRPCRegisterService(mux, server))
	srv := drpcserver.New(mux)

	accepted := make(chan error, 1)
	ctx.Run(func(ctx context.Context) {
		c, err := lis.Accept()
		accepted <- err
		if err != nil {
			return
		}
		_ = srv.ServeOne(ctx, c)
	})

	c, err := new(net.Dialer).DialContext(b.Context(), "tcp", lis.Addr().String())
	if err != nil {
		_ = lis.Close()
		ctx.Close()
		b.Fatal(err)
	}
	if err := <-accepted; err != nil {
		_ = c.Close()
		ctx.Close()
		b.Fatal(err)
	}

	conn := drpcconn.New(c)
	return NewDRPCServiceClient(conn), func() {
		_ = conn.Close()
		ctx.Close()
	}
}
