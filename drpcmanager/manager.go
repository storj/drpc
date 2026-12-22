// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcmanager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unique"

	"github.com/zeebo/errs"

	"storj.io/drpc"
	"storj.io/drpc/drpcdebug"
	"storj.io/drpc/drpcmetadata"
	"storj.io/drpc/drpcsignal"
	"storj.io/drpc/drpcstream"
	"storj.io/drpc/drpcwire"
	"storj.io/drpc/internal/drpcopts"
)

var managerClosed = errs.Class("manager closed")

// Outcomes reported to the cancel callback when a soft cancel is attempted. They
// distinguish the case that keeps the transport from the two that destroy it,
// which is the difference between reusing a connection and dialing a new one.
const (
	// cancelClean means the transport was kept, either because the cancel was
	// delivered or because the stream had already terminated.
	cancelClean = "clean"

	// cancelBusy means the stream was still sending when the cancel arrived, so
	// the transport had to be destroyed. If SoftCancelGrace is set, the grace
	// period elapsed without the send finishing.
	cancelBusy = "busy"

	// cancelError means sending the cancel failed, so the transport had to be
	// destroyed.
	cancelError = "error"
)

// Bounds on how often a busy soft cancel retries within its grace period. The
// first retry is cheap so that the common case of a send that is nearly done is
// picked up quickly, and the backoff keeps a long grace from spinning.
const (
	softCancelMinBackoff = 100 * time.Microsecond
	softCancelMaxBackoff = 5 * time.Millisecond

	// softCancelWriteTimeout bounds the cancel write when there is no
	// SoftCancelGrace. A remote that has not read the cancel by then may never
	// read it, so the cancel is treated as busy and the transport is closed.
	softCancelWriteTimeout = 100 * time.Millisecond
)

// Options controls configuration settings for a manager.
type Options struct {
	// WriterBufferSize controls the size of the buffer that we will fill before
	// flushing. Normal writes to streams typically issue a flush explicitly.
	WriterBufferSize int

	// Reader are passed to any readers the manager creates.
	Reader drpcwire.ReaderOptions

	// Stream are passed to any streams the manager creates.
	Stream drpcstream.Options

	// SoftCancel controls if a context cancel will cause the transport to be
	// closed or, if true, a soft cancel message will be attempted if possible.
	// A soft cancel can reduce the amount of closed and dialed connections at
	// the potential cost of higher latencies if there is latent data still
	// being flushed when the cancel happens.
	SoftCancel bool

	// SoftCancelGrace bounds how long a soft cancel will wait for a concurrent
	// send on the stream to finish before giving up and hard canceling. It only
	// applies when SoftCancel is set.
	//
	// A stream that is sending when the cancel arrives cannot be softly canceled
	// immediately, and without a grace period the transport is destroyed. For
	// clients whose streams send and receive concurrently, that race is both
	// benign and common, so paying a dial and a handshake for it is a poor
	// trade. A grace period on the order of milliseconds lets the send finish so
	// the cancel can be delivered and the transport reused.
	//
	// While waiting, new sends on the stream fail with the context error, and an
	// in-flight send stops at the next frame boundary. The stream itself is not
	// canceled until the wait ends, so a caller blocked on the stream, such as in
	// a receive, can observe the cancel up to SoftCancelGrace later than it
	// otherwise would.
	//
	// A wedged transport still gets torn down: the wait is bounded, and it never
	// blocks on the write itself. If zero or negative, no grace is given and a
	// concurrent send hard cancels immediately. The cancel write itself is
	// still bounded, to 100ms.
	SoftCancelGrace time.Duration

	// InactivityTimeout is the amount of time the manager will wait when
	// creating a NewServerStream. It only includes the time it is reading
	// packets from the remote client. In other words, it only includes the time
	// that the client could delay before invoking an RPC. If zero or negative,
	// no timeout is used.
	InactivityTimeout time.Duration

	// Internal contains options that are for internal use only.
	Internal drpcopts.Manager
}

// Manager handles the logic of managing a transport for a drpc client or
// server. It ensures that the connection is always being read from, that it is
// closed in the case that the manager is and forwarding drpc protocol messages
// to the appropriate stream.
type Manager struct {
	tr   drpc.Transport
	wr   *drpcwire.Writer
	rd   *drpcwire.Reader
	opts Options

	sem     drpcsignal.Chan // held by the active stream
	sbuf    streamBuffer    // largest stream id created
	invokes chan invoke     // invokes read by manageReader
	taken   chan struct{}   // NewServerStream took an invoke
	sfin    chan struct{}   // shared signal for stream finished
	streams chan streamInfo // channel to signal that a stream should start
	client  atomic.Bool     // set by NewClientStream; the peer must not invoke

	sigs struct {
		term   drpcsignal.Signal // set when the manager should start terminating
		stream drpcsignal.Signal // set when the manage streams goroutine is done
		read   drpcsignal.Signal // set after the goroutine reading from the transport is done
		tport  drpcsignal.Signal // set after the transport has been closed
	}
}

type streamInfo struct {
	ctx    context.Context
	stream *drpcstream.Stream
	cli    bool
}

// New returns a new Manager for the transport.
func New(tr drpc.Transport) *Manager {
	return NewWithOptions(tr, Options{})
}

// NewWithOptions returns a new manager for the transport. It uses the provided
// options to manage details of how it uses it.
func NewWithOptions(tr drpc.Transport, opts Options) *Manager {
	m := &Manager{
		tr:   tr,
		rd:   drpcwire.NewReaderWithOptions(tr, opts.Reader),
		opts: opts,

		invokes: make(chan invoke),
		taken:   make(chan struct{}, 1),
		sfin:    make(chan struct{}, 1),
		streams: make(chan streamInfo),
	}

	// A wrapper can inherit the socket's writev while overriding Write.
	// Restrict net.Buffers to bare sockets so it can't bypass the override.
	tw := transportWriter{m}
	switch tr.(type) {
	case *net.TCPConn, *net.UnixConn:
		m.wr = drpcwire.NewWriterWithBuffers(vecTransportWriter{tw}, opts.WriterBufferSize)
	default:
		m.wr = drpcwire.NewWriter(tw, opts.WriterBufferSize)
	}

	// initialize the stream buffer
	m.sbuf.init()

	// this semaphore controls the number of concurrent streams. it MUST be 1.
	m.sem.Make(1)

	// set the internal stream options
	drpcopts.SetStreamTransport(&m.opts.Stream.Internal, m.tr)
	drpcopts.SetStreamFin(&m.opts.Stream.Internal, m.sfin)

	go m.manageReader()
	go m.manageStreams()

	return m
}

// String returns a string representation of the manager.
func (m *Manager) String() string { return fmt.Sprintf("<man %p>", m) }

func (m *Manager) log(what string, cb func() string) {
	if drpcdebug.Enabled {
		drpcdebug.Log(func() (_, _, _ string) { return m.String(), what, cb() })
	}
}

//
// helpers
//

// acquireSemaphore attempts to acquire the semaphore protecting streams. If the
// context is canceled or the manager is terminated, it returns an error.
func (m *Manager) acquireSemaphore(ctx context.Context) error {
	if err, ok := m.sigs.term.Get(); ok {
		return err
	} else if err := ctx.Err(); err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()

	case <-m.sigs.term.Signal():
		return m.sigs.term.Err()

	case m.sem.Get() <- struct{}{}:
		if err := m.waitForPreviousStream(ctx); err != nil {
			m.sem.Recv()
			return err
		}
		return nil
	}
}

// waitForPreviousStream will, if there was a previous stream, ensure it is
// Closed and then wait until it is in the Finished state, where it will no
// longer make any reads or writes on the transport. It exits early if the
// context is canceled or the manager is terminated.
func (m *Manager) waitForPreviousStream(ctx context.Context) (err error) {
	prev := m.sbuf.Get()
	if prev == nil {
		return nil
	}

	// if the stream is not finished yet, we need to wait for it to be
	// finished before letting the next stream to start.
	if prev.IsFinished() {
		return nil
	}

	m.log("WAIT", prev.String)

	select {
	case <-ctx.Done():
		return ctx.Err()

	case <-m.sigs.term.Signal():
		return m.sigs.term.Err()

	case <-prev.Finished():
		return nil
	}
}

// terminate puts the Manager into a terminal state and closes any resources
// that need to be closed to signal the state change.
func (m *Manager) terminate(err error) {
	if m.sigs.term.Set(err) {
		m.log("TERM", func() string { return fmt.Sprint(err) })
		m.sigs.tport.Set(m.tr.Close())
		m.sbuf.Close()
	}
}

// transportWriter writes to the manager's transport, terminating the manager
// if a write fails. The writer's errors are sticky, so every later stream would
// fail too, and the remote may be left waiting on a partial frame that never
// completes, so the failure would otherwise go unnoticed.
type transportWriter struct{ m *Manager }

func (w transportWriter) Write(p []byte) (int, error) {
	n, err := w.m.tr.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.m.terminate(managerClosed.Wrap(closedIfReset(err)))
	}
	return n, err
}

// vecTransportWriter uses writev on TCP and Unix sockets.
type vecTransportWriter struct{ transportWriter }

func (w vecTransportWriter) WriteBuffers(bufs *net.Buffers) (int64, error) {
	n, err := bufs.WriteTo(w.m.tr)
	if err == nil && len(*bufs) > 0 {
		// A short write leaves the peer waiting for the rest of the frame.
		err = io.ErrShortWrite
	}
	if err != nil {
		w.m.terminate(managerClosed.Wrap(closedIfReset(err)))
	}
	return n, err
}

//
// manage reader
//

// manageReader is always reading a packet and dispatching it to the appropriate
// stream or queue. It sets the read signal when it exits so that one can wait
// to ensure that no one is reading on the reader. It sets the term signal if
// there is any error reading packets.
func (m *Manager) manageReader() {
	defer m.sigs.read.Set(nil)

	var pkt drpcwire.Packet
	var err error
	var run int

	// Only attach metadata to an invoke with the same stream ID.
	var meta map[string]string
	var metaID uint64

	for !m.sigs.term.IsSet() {
		// if we have a run of "small" packets, drop the buffer to release
		// memory so that a burst of large packets does not cause eternally
		// large heap usage.
		if run > 10 {
			pkt.Data = nil
			run = 0
		}

		pkt, err = m.rd.ReadPacketUsing(pkt.Data[:0])
		if err != nil {
			m.terminate(managerClosed.Wrap(closedIfReset(err)))
			return
		}

		if len(pkt.Data) < cap(pkt.Data)/4 {
			run++
		} else {
			run = 0
		}

		m.log("READ", pkt.String)

	again:
		switch curr := m.sbuf.Get(); {
		// if the packet is for the current stream, deliver it.
		case curr != nil && pkt.ID.Stream == curr.ID():
			if err := curr.HandlePacket(pkt); err != nil {
				m.terminate(managerClosed.Wrap(err))
				return
			}

		// if an old message has been sent, just ignore it.
		case curr != nil && pkt.ID.Stream < curr.ID():

		// if any invoke sequence is being sent, close any old unterminated
		// stream and forward it to be handled.
		case pkt.Kind == drpcwire.KindInvoke || pkt.Kind == drpcwire.KindInvokeMetadata:
			if m.client.Load() {
				m.terminate(managerClosed.Wrap(drpc.ProtocolError.New("invoke sent to a client")))
				return
			}
			if curr != nil && !curr.IsTerminated() {
				curr.Cancel(context.Canceled)
			}

			// Decode metadata here to avoid waking NewServerStream twice.
			// Pass decode errors through immediately so NewServerStream can
			// report them.
			var inv invoke
			if pkt.Kind == drpcwire.KindInvokeMetadata {
				meta, inv.err = drpcmetadata.Decode(pkt.Data)
				metaID = pkt.ID.Stream
				if inv.err == nil {
					continue
				}
			} else {
				inv.sid = pkt.ID.Stream
				inv.rpc = pkt.Data
				if metaID == pkt.ID.Stream {
					inv.meta = meta
				}
				meta, metaID = nil, 0
			}

			select {
			case m.invokes <- inv:
			case <-m.sigs.term.Signal():
				return
			}

			// Wait for NewServerStream to publish the stream before reusing
			// the packet buffer. Reading ahead and waiting in sbuf.Wait was
			// slower.
			select {
			case <-m.taken:
			case <-m.sigs.term.Signal():
				return
			}

		// Unknown controls may precede Invoke. Waiting for the stream
		// would block the reader from ever seeing that Invoke.
		case pkt.Control && !pkt.Kind.Known():
			continue

		// a non-invoke packet should be delivered to some stream so we wait for
		// a new stream to be created and try again. like an invoke, we
		// implicitly close any previous stream.
		default:
			if curr != nil && !curr.IsTerminated() {
				curr.Cancel(context.Canceled)
			}

			if !m.sbuf.Wait(curr.ID()) {
				return
			}
			goto again
		}
	}
}

//
// manage streams
//

// newStream creates a stream value with the appropriate configuration for this manager.
func (m *Manager) newStream(ctx context.Context, sid uint64, kind, rpc string) (*drpcstream.Stream, error) {
	opts := m.opts.Stream
	drpcopts.SetStreamKind(&opts.Internal, kind)
	drpcopts.SetStreamRPC(&opts.Internal, rpc)
	if cb := drpcopts.GetManagerStatsCB(&m.opts.Internal); cb != nil {
		drpcopts.SetStreamStats(&opts.Internal, cb(rpc))
	}

	stream := drpcstream.NewWithOptions(ctx, sid, m.wr, opts)
	select {
	case m.streams <- streamInfo{ctx: ctx, stream: stream, cli: kind == "cli"}:
		m.sbuf.Set(stream)
		m.log("STREAM", stream.String)
		return stream, nil

	case <-m.sigs.term.Signal():
		return nil, m.sigs.term.Err()
	}
}

// invoke carries a request and its metadata from manageReader to
// NewServerStream, or a metadata decoding error. The reader can reuse the
// storage for rpc as soon as NewServerStream signals taken.
type invoke struct {
	sid  uint64
	rpc  []byte
	meta map[string]string
	err  error
}

// manageStreams reads from the streams channel for stream infos and runs the
// manageStream function on them.
func (m *Manager) manageStreams() {
	defer m.sigs.stream.Set(nil)

	for {
		select {
		case si := <-m.streams:
			m.manageStream(si.ctx, si.stream, si.cli)

		case <-m.sigs.term.Signal():
			return
		}
	}
}

// cancelOutcome reports how a soft cancel attempt ended to the callback set in
// the internal options, if any. Only tests set it.
func (m *Manager) cancelOutcome(busy bool, err error) {
	cb := drpcopts.GetManagerCancelCB(&m.opts.Internal)
	if cb == nil {
		return
	}

	switch {
	case err != nil:
		cb(cancelError)
	case busy:
		cb(cancelBusy)
	default:
		cb(cancelClean)
	}
}

// sendCancel attempts to send a soft cancel for the stream, retrying within the
// SoftCancelGrace window if the stream is busy sending something else.
//
// SendCancel never blocks on a lock: it reports busy rather than waiting on a
// mutex that a wedged transport write may hold forever. That property is what
// lets a dead transport still be torn down, so it is preserved here by polling
// with backoff instead of waiting. The attempts, the first one included, run in
// their own goroutine so that a cancel write that stalls still cannot outlive
// the grace period, or softCancelWriteTimeout without one: on expiry busy is
// reported, the caller terminates the transport, and the stalled write is
// unblocked.
func (m *Manager) sendCancel(ctx context.Context, stream *drpcstream.Stream) (busy bool, err error) {
	defer func() { m.cancelOutcome(busy, err) }()

	grace := m.opts.SoftCancelGrace > 0
	timeout := m.opts.SoftCancelGrace
	var term <-chan struct{}
	if grace {
		// the transport may go away while we wait, so there is nothing
		// left to preserve by waiting. without grace, a failed cancel
		// write terminates the manager and reports its own error.
		term = m.sigs.term.Signal()

		// stop new sends from starting so that only the send already in
		// flight has to finish. otherwise a caller sending back to back
		// would keep retaking the write lock and the grace would almost
		// always elapse.
		stream.StopWrites(ctx.Err())
	} else {
		// a concurrent send still hard cancels immediately, but a remote
		// that stopped reading must not block the cancel write forever.
		timeout = softCancelWriteTimeout
	}

	stop := make(chan struct{})
	defer close(stop)

	type attempt struct {
		busy bool
		err  error
	}
	result := make(chan attempt, 1)
	go func() {
		busy, err := retryCancel(ctx, stream, grace, stop)
		result <- attempt{busy, err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case a := <-result:
		return a.busy, a.err

	case <-timer.C:
		return true, nil

	case <-term:
		return true, nil
	}
}

// retryCancel calls SendCancel until it is no longer busy. With retry, it
// backs off between attempts until stop is closed; otherwise it makes one.
func retryCancel(ctx context.Context, stream *drpcstream.Stream, retry bool, stop <-chan struct{}) (bool, error) {
	delay := softCancelMinBackoff
	timer := time.NewTimer(delay)
	defer timer.Stop()

	for {
		if busy, err := stream.SendCancel(ctx.Err()); err != nil || !busy || !retry {
			return busy, err
		}

		select {
		case <-stop:
			return true, nil
		case <-timer.C:
		}

		if delay *= 2; delay > softCancelMaxBackoff {
			delay = softCancelMaxBackoff
		}
		timer.Reset(delay)
	}
}

// manageStream watches the context and the stream and returns when the stream
// is finished, canceling the stream if the context is canceled.
func (m *Manager) manageStream(ctx context.Context, stream *drpcstream.Stream, cli bool) {
	select {
	case <-m.sigs.term.Signal():
		err := m.sigs.term.Err()
		if errors.Is(err, io.EOF) {
			err = context.Canceled
		}
		stream.Cancel(err)
		<-m.sfin
		m.sem.Recv()

	case <-m.sfin:
		m.sem.Recv()

	case <-ctx.Done():
		m.log("CANCEL", stream.String)

		// the stream context is done when the stream finishes, and callers
		// such as a pool reuse the transport once it is. a done context means
		// the stream already finished and needs no cancel. otherwise hold it
		// until this returns, so that a cancel that still closes the
		// transport, even one racing the stream finishing, is never seen by
		// someone already reusing it.
		if !stream.HoldContext() {
			<-m.sfin
			m.sem.Recv()
			return
		}
		defer stream.ReleaseContext()

		// a client stream whose invoke is not fully written cannot be soft
		// canceled: the remote has no stream for the cancel to go to and would
		// wait for one forever. Invoked only ever goes from false to true, so
		// once it is true the cancel is always written after the invoke.
		if m.opts.SoftCancel && (!cli || stream.Invoked()) {
			// allow a new stream to begin.
			m.sem.Recv()

			// attempt to send the soft cancel. if it fails or if the stream is
			// busy sending something else, then we have to hard cancel.
			if busy, err := m.sendCancel(ctx, stream); err != nil {
				m.terminate(err)
			} else if busy {
				m.log("BUSY", stream.String)
				// record the cancel before closing the transport, so that the
				// send it interrupts reports the context error rather than
				// the closed transport.
				stream.TryCancel(ctx.Err())
				m.terminate(ctx.Err())
			}
			stream.Cancel(ctx.Err())

			// wait for the stream to signal that it is finished.
			<-m.sfin
		} else {
			// If the stream isn't already finished, we have to terminate the
			// transport to do an active cancel. If it is already finished,
			// there is no need. A Close or CloseSend may hold the stream
			// mutex while waiting on a write that only terminating unblocks,
			// so in that case terminate before waiting to cancel. Any other
			// holder of the mutex looks the same, so a stream that is just
			// finishing can lose its transport too. That only costs a dial,
			// while waiting on the mutex could block forever.
			finished, ok := stream.TryCancel(ctx.Err())
			if !finished {
				m.log("UNFIN", stream.String)
				m.terminate(ctx.Err())
			} else {
				m.log("CLEAN", stream.String)
			}
			if !ok {
				stream.Cancel(ctx.Err())
			}

			// a soft cancel was wanted but the invoke was still being sent, so
			// count it with the busy ones.
			if m.opts.SoftCancel {
				m.cancelOutcome(!finished, nil)
			}

			// wait for the stream to signal that it is finished.
			<-m.sfin

			// allow a new stream to begin.
			m.sem.Recv()
		}
	}
}

//
// exported interface
//

// Closed returns a channel that is closed once the manager is closed.
func (m *Manager) Closed() <-chan struct{} {
	return m.sigs.term.Signal()
}

// Unblocked returns a channel that is closed when the manager is no longer
// blocked from creating a new stream due to a previous stream's soft cancel. It
// should not be called concurrently with NewClientStream or NewServerStream and
// the return result is only valid until the next call to NewClientStream or
// NewServerStream.
func (m *Manager) Unblocked() <-chan struct{} {
	if prev := m.sbuf.Get(); prev != nil {
		return prev.Context().Done()
	}
	return closedCh
}

// Close closes the transport the manager is using.
func (m *Manager) Close() error {
	m.terminate(managerClosed.New("Close called"))

	m.sigs.stream.Wait()
	m.sigs.read.Wait()
	m.sigs.tport.Wait()

	return m.sigs.tport.Err()
}

// NewClientStream starts a stream on the managed transport for use by a client.
func (m *Manager) NewClientStream(ctx context.Context, rpc string) (stream *drpcstream.Stream, err error) {
	m.client.Store(true)
	if err := m.acquireSemaphore(ctx); err != nil {
		return nil, err
	}

	return m.newStream(ctx, m.sbuf.Get().ID()+1, "cli", rpc)
}

// NewServerStream starts a stream on the managed transport for use by a server.
// It does this by waiting for the client to issue an invoke message and
// returning the details.
func (m *Manager) NewServerStream(ctx context.Context) (stream *drpcstream.Stream, rpc string, err error) {
	if err := m.acquireSemaphore(ctx); err != nil {
		return nil, "", err
	}
	defer func() {
		if err != nil {
			m.sem.Recv()
		}
	}()

	var timeoutCh <-chan time.Time

	// set up the timeout on the context if necessary.
	if timeout := m.opts.InactivityTimeout; timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	select {
	case <-timeoutCh:
		return nil, "", context.DeadlineExceeded

	case <-ctx.Done():
		return nil, "", ctx.Err()

	case <-m.sigs.term.Signal():
		return nil, "", m.sigs.term.Err()

	case inv := <-m.invokes:
		// Intern the RPC name before the reader reuses the packet buffer.
		rpc = unique.Make(string(inv.rpc)).Value()

		// A second invoke must be able to cancel this stream. If it arrives
		// before publication, the reader and handler can each wait for the
		// other.
		defer func() { m.taken <- struct{}{} }()

		if inv.err != nil {
			return nil, "", inv.err
		}
		if inv.meta != nil {
			ctx = drpcmetadata.AddPairs(ctx, inv.meta)
		}
		stream, err := m.newStream(ctx, inv.sid, "srv", rpc)
		return stream, rpc, err
	}
}

// closedIfReset wraps err in drpc.ClosedError if it is a connection reset, so
// that a reset is reported the same way whether a read or a write hits it.
func closedIfReset(err error) error {
	if isConnectionReset(err) {
		return drpc.ClosedError.Wrap(err)
	}
	return err
}

func isConnectionReset(err error) bool {
	var operr *net.OpError
	if !errors.As(err, &operr) {
		return false
	}
	if errors.Is(operr.Err, syscall.ECONNRESET) {
		return true
	}
	msg := strings.ToLower(operr.Err.Error())
	if strings.Contains(msg, "connection reset by peer") {
		return true
	}
	if strings.Contains(msg, "connection was forcibly closed by the remote host") {
		return true
	}
	if strings.Contains(msg, strings.ToLower(syscall.ECONNRESET.Error())) {
		return true
	}
	return false
}
