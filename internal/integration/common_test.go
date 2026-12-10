// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package integration

import (
	"context"
	"errors"
	"hash/fnv"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"

	"github.com/zeebo/assert"
	"github.com/zeebo/errs"

	"storj.io/drpc"
	"storj.io/drpc/drpcconn"
	"storj.io/drpc/drpcerr"
	"storj.io/drpc/drpcmanager"
	"storj.io/drpc/drpcmetadata"
	"storj.io/drpc/drpcmux"
	"storj.io/drpc/drpcserver"
	"storj.io/drpc/drpcsignal"
	"storj.io/drpc/drpcstream"
	"storj.io/drpc/drpctest"
)

//
// helpers
//

func data(n int64) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(int(n) + i)
	}
	return out
}

func in(n int64) *In   { return &In{In: n} }
func out(n int64) *Out { return &Out{Out: n} }

type setup struct {
	name         string
	tcp, wrapped bool
}

var setups = []setup{
	{name: "pipe"},
	{name: "pipe-wrapped", wrapped: true},
	{name: "tcp", tcp: true},
	{name: "tcp-wrapped", tcp: true, wrapped: true},
}

// Pick a reproducible setup for tests that only need one connection. The
// test name's hash spreads such tests across the transports, so each name
// always runs on the same one; use forEachSetup when a test must cover all
// of them.
func setupOf(t testing.TB) setup {
	h := fnv.New32a()
	_, _ = h.Write([]byte(t.Name()))
	return setups[h.Sum32()%uint32(len(setups))]
}

func forEachSetup(t *testing.T, test func(*testing.T, setup)) {
	for _, cfg := range setups {
		t.Run(cfg.name, func(t *testing.T) { test(t, cfg) })
	}
}

func createRawConnection(t testing.TB, server DRPCServiceServer, ctx *drpctest.Tracker) *drpcconn.Conn {
	return setupOf(t).rawConnection(t, server, ctx)
}

// createRawPipeConnection uses net.Pipe so writes block until the peer reads
// them.
func createRawPipeConnection(t testing.TB, server DRPCServiceServer, ctx *drpctest.Tracker) *drpcconn.Conn {
	cfg := setupOf(t)
	cfg.tcp = false
	return cfg.rawConnection(t, server, ctx)
}

func (cfg setup) rawConnection(t testing.TB, server DRPCServiceServer, ctx *drpctest.Tracker) *drpcconn.Conn {
	mux := drpcmux.New()
	assert.NoError(t, DRPCRegisterService(mux, server))

	var handler drpc.Handler = mux
	if cfg.wrapped {
		handler = wrappingHandler{mux}
	}

	var c1, c2 net.Conn
	if !cfg.tcp {
		c1, c2 = net.Pipe()
	} else {
		c1, c2 = tcpPair(t)
		if cfg.wrapped {
			c1, c2 = invertingConn{c1.(*net.TCPConn)}, invertingConn{c2.(*net.TCPConn)}
		}
	}

	srv := drpcserver.New(handler)
	ctx.Run(func(ctx context.Context) { _ = srv.ServeOne(ctx, c1) })
	return drpcconn.NewWithOptions(c2, drpcconn.Options{
		Manager: drpcmanager.Options{
			SoftCancel: true,
		},
	})
}

// tcpPair returns both ends of a loopback TCP connection.
func tcpPair(t testing.TB) (net.Conn, net.Conn) {
	lis, err := new(net.ListenConfig).Listen(context.Background(), "tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	defer func() { _ = lis.Close() }()

	// A loopback connection can wait in the listen queue until Accept.
	c2, err := new(net.Dialer).DialContext(t.Context(), "tcp", lis.Addr().String())
	assert.NoError(t, err)
	c1, err := lis.Accept()
	if err != nil {
		_ = c2.Close()
		t.Fatalf("accept loopback connection: %v", err)
	}
	return c1, c2
}

// invertingConn inverts every byte it reads and writes. It embeds the
// *net.TCPConn, and so inherits the methods net.Buffers would use to write
// through the socket directly.
type invertingConn struct{ *net.TCPConn }

func (c invertingConn) Read(p []byte) (int, error) {
	n, err := c.TCPConn.Read(p)
	invert(p[:n])
	return n, err
}

func (c invertingConn) Write(p []byte) (int, error) {
	q := append([]byte(nil), p...)
	invert(q)
	return c.TCPConn.Write(q)
}

func invert(p []byte) {
	for i := range p {
		p[i] = ^p[i]
	}
}

// wrappingHandler wraps each stream as tracing middleware would.
type wrappingHandler struct{ drpc.Handler }

func (h wrappingHandler) HandleRPC(stream drpc.Stream, rpc string) error {
	return h.Handler.HandleRPC(wrappedStream{stream.(*drpcstream.Stream)}, rpc)
}

type wrappedStream struct{ *drpcstream.Stream }

func (s wrappedStream) MsgSend(msg drpc.Message, enc drpc.Encoding) error {
	return s.Stream.MsgSend(msg, enc)
}

func createConnection(t testing.TB, server DRPCServiceServer) (DRPCServiceClient, func()) {
	return setupOf(t).connection(t, server)
}

func (cfg setup) connection(t testing.TB, server DRPCServiceServer) (DRPCServiceClient, func()) {
	ctx := drpctest.NewTracker(t)
	conn := cfg.rawConnection(t, server, ctx)
	return NewDRPCServiceClient(conn), func() {
		_ = conn.Close()
		ctx.Close()
	}
}

//
// server impl
//

type impl struct {
	Method1Fn func(ctx context.Context, in *In) (*Out, error)
	Method2Fn func(stream DRPCService_Method2Stream) error
	Method3Fn func(in *In, stream DRPCService_Method3Stream) error
	Method4Fn func(stream DRPCService_Method4Stream) error
}

func (i impl) Method1(ctx context.Context, in *In) (*Out, error) {
	return i.Method1Fn(ctx, in)
}

func (i impl) Method2(stream DRPCService_Method2Stream) error {
	return i.Method2Fn(stream)
}

func (i impl) Method3(in *In, stream DRPCService_Method3Stream) error {
	return i.Method3Fn(in, stream)
}

func (i impl) Method4(stream DRPCService_Method4Stream) error {
	return i.Method4Fn(stream)
}

//
// standard impl
//

func countRequests(recv func() (*In, error)) (int64, error) {
	for n := int64(0); ; n++ {
		_, err := recv()
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return 0, err
		}
	}
}

var standardImpl = impl{
	Method1Fn: func(ctx context.Context, in *In) (*Out, error) {
		if in.In != 1 {
			return nil, drpcerr.WithCode(errs.New("test"), uint64(in.In))
		}

		var out int64 = 1
		if metadata, ok := drpcmetadata.Get(ctx); ok {
			v, _ := strconv.ParseInt(metadata["inc"], 10, 64)
			out += v
		}

		return &Out{Out: out, Data: in.Data}, nil
	},

	Method2Fn: func(stream DRPCService_Method2Stream) error {
		n, err := countRequests(stream.Recv)
		if err != nil {
			return err
		}
		return stream.SendAndClose(&Out{Out: n})
	},

	Method3Fn: func(_ *In, stream DRPCService_Method3Stream) error {
		for range 3 {
			if err := stream.Send(&Out{Out: 3}); err != nil {
				return err
			}
		}
		return nil
	},

	Method4Fn: func(stream DRPCService_Method4Stream) error {
		n, err := countRequests(stream.Recv)
		if err != nil {
			return err
		}
		for range n {
			if err := stream.Send(&Out{Out: n}); err != nil {
				return err
			}
		}
		return nil
	},
}

//
// drpc.Transport that signals when calls are made and blocks until closed
//

type transportSignaler struct {
	read  drpcsignal.Signal
	write drpcsignal.Signal
	done  drpcsignal.Signal
}

func (w *transportSignaler) Close() error {
	w.done.Set(nil)
	return nil
}

func (w *transportSignaler) Read(p []byte) (n int, err error) {
	w.read.Set(nil)
	<-w.done.Signal()
	return 0, io.ErrUnexpectedEOF
}

func (w *transportSignaler) Write(p []byte) (n int, err error) {
	w.write.Set(nil)
	<-w.done.Signal()
	return 0, io.ErrUnexpectedEOF
}

//
// drpc.Transport that allows one to control when blocking starts/stops
//

type transportBlocker struct {
	cond  *sync.Cond
	done  bool
	write bool
}

func newTransportBlocker() *transportBlocker {
	return &transportBlocker{
		cond:  sync.NewCond(new(sync.Mutex)),
		write: true,
	}
}

func (w *transportBlocker) BlockWrites() {
	w.cond.L.Lock()
	defer w.cond.L.Unlock()

	w.write = false
	w.cond.Broadcast()
}

func (w *transportBlocker) UnblockWrites() {
	w.cond.L.Lock()
	defer w.cond.L.Unlock()

	w.write = true
	w.cond.Broadcast()
}

func (w *transportBlocker) Read(p []byte) (n int, err error) {
	w.cond.L.Lock()
	defer w.cond.L.Unlock()

	for !w.done {
		w.cond.Wait()
	}

	return 0, io.EOF
}

func (w *transportBlocker) Write(p []byte) (n int, err error) {
	w.cond.L.Lock()
	defer w.cond.L.Unlock()

	for !w.write && !w.done {
		w.cond.Wait()
	}

	if w.done {
		return 0, io.EOF
	}
	return len(p), nil
}

func (w *transportBlocker) Close() error {
	w.cond.L.Lock()
	defer w.cond.L.Unlock()

	w.done = true
	w.cond.Broadcast()
	return nil
}
