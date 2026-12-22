// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcstream

import (
	"context"
	"fmt"
	"io"
	"runtime/trace"
	"sync"
	"sync/atomic"

	"github.com/zeebo/errs"

	"storj.io/drpc"
	"storj.io/drpc/drpcctx"
	"storj.io/drpc/drpcdebug"
	"storj.io/drpc/drpcenc"
	"storj.io/drpc/drpcsignal"
	"storj.io/drpc/drpcwire"
	"storj.io/drpc/internal/drpcbuf"
	"storj.io/drpc/internal/drpcopts"
)

// Options controls configuration settings for a stream.
type Options struct {
	// SplitSize controls the default size we split packets into frames.
	SplitSize int

	// ManualFlush controls if the stream will automatically flush after every
	// message send. Note that flushing is not part of the drpc.Stream
	// interface, so if you use this you must be ready to type assert and call
	// RawFlush dynamically.
	ManualFlush bool

	// MaximumBufferSize causes the Stream to drop any internal buffers that are
	// larger than this amount to control maximum memory usage at the expense of
	// more allocations. 0 is unlimited.
	MaximumBufferSize int

	// Internal contains options that are for internal use only.
	Internal drpcopts.Stream
}

// Stream represents an rpc actively happening on a transport.
type Stream struct {
	ctx  streamCtx
	opts Options
	fin  chan<- struct{}
	task *trace.Task

	write inspectMutex
	read  inspectMutex
	flush sync.Once

	id   drpcwire.ID
	wr   *drpcwire.Writer
	pbuf packetBuffer
	slot *[]byte // marshal buffer, returned to the pool once the stream finishes

	mu inspectMutex // protects state transitions
	// ctxHold says who makes the stream context done: ctxFinish when the
	// stream finishes, ctxHeld once HoldContext succeeded, ctxFinishing while
	// checkFinished closes Done, ctxDone after.
	ctxHold atomic.Uint32

	sigs struct {
		send   drpcsignal.Signal // set when done sending messages
		recv   drpcsignal.Signal // set when done receiving messages
		term   drpcsignal.Signal // set when the stream is terminating and no new ops should begin
		fin    drpcsignal.Signal // set when the stream is finished and all ops are complete
		cancel drpcsignal.Signal // set when externally canceled
		stop   drpcsignal.Signal // set when no new writes should begin
		invoke drpcsignal.Signal // set when an invoke packet has been fully written
	}
}

var _ drpc.Stream = (*Stream)(nil)

const (
	ctxFinish = iota
	ctxHeld
	ctxFinishing
	ctxDone
)

// New returns a new stream bound to the context with the given stream id and
// will use the writer to write messages on. It is important use monotonically
// increasing stream ids within a single transport.
func New(ctx context.Context, sid uint64, wr *drpcwire.Writer) *Stream {
	return NewWithOptions(ctx, sid, wr, Options{})
}

// NewWithOptions returns a new stream bound to the context with the given
// stream id and will use the writer to write messages on. It is important use
// monotonically increasing stream ids within a single transport. The options
// are used to control details of how the Stream operates.
func NewWithOptions(ctx context.Context, sid uint64, wr *drpcwire.Writer, opts Options) *Stream {
	var task *trace.Task
	if trace.IsEnabled() {
		kind, rpc := drpcopts.GetStreamKind(&opts.Internal), drpcopts.GetStreamRPC(&opts.Internal)
		if kind != "" && rpc != "" {
			ctx, task = trace.NewTask(ctx, kind+rpc)
		}
	}

	s := &Stream{
		ctx: streamCtx{
			Context: ctx,
			tr:      drpcopts.GetStreamTransport(&opts.Internal),
		},
		opts: opts,
		fin:  drpcopts.GetStreamFin(&opts.Internal),
		task: task,

		id: drpcwire.ID{Stream: sid},
		wr: wr.Reset(),
	}

	// initialize the packet buffer
	s.pbuf.init()

	return s
}

// String returns a string representation of the stream.
func (s *Stream) String() string {
	return fmt.Sprintf("<str %p s:%d k:%s r:%s>",
		s, s.id.Stream, drpcopts.GetStreamKind(&s.opts.Internal), drpcopts.GetStreamRPC(&s.opts.Internal),
	)
}

func (s *Stream) log(what string, cb func() string) {
	if drpcdebug.Enabled {
		drpcdebug.Log(func() (_, _, _ string) { return s.String(), what, cb() })
	}
	if s.task != nil {
		trace.Log(&s.ctx, what, cb())
	}
}

//
// context
//

// streamCtx avoids having to allocate a Done channel until it is requested.
type streamCtx struct {
	context.Context
	tr  drpc.Transport
	sig drpcsignal.Signal
}

// Value checks for the drpc.Transport key and forwards if necessary.
// We do this because using drpcctx to make a new context would cause
// an extra allocation.
func (s *streamCtx) Value(key any) any {
	if s.tr != nil && key == (drpcctx.TransportKey{}) {
		return s.tr
	}
	return s.Context.Value(key)
}

// Done returns the stored channel instead of the parent Done channel.
func (s *streamCtx) Done() <-chan struct{} { return s.sig.Signal() }

// Err returns the error that has been set when the done channel is closed.
func (s *streamCtx) Err() error { return s.sig.Err() }

// Context returns the context associated with the stream. It is closed when
// the Stream will no longer issue any writes or reads.
func (s *Stream) Context() context.Context { return &s.ctx }

//
// accessors
//

// ID returns the stream id.
func (s *Stream) ID() uint64 {
	if s == nil {
		return 0
	}
	return s.id.Stream
}

// Terminated returns a channel that is closed when the stream has been
// terminated.
func (s *Stream) Terminated() <-chan struct{} { return s.sigs.term.Signal() }

// IsTerminated returns true if the stream has been terminated.
func (s *Stream) IsTerminated() bool { return s.sigs.term.IsSet() }

// Finished returns a channel that is closed when the stream is fully finished
// and will no longer issue any writes or reads.
func (s *Stream) Finished() <-chan struct{} { return s.sigs.fin.Signal() }

// IsFinished returns true if the stream is fully finished and will no longer
// issue any writes or reads.
func (s *Stream) IsFinished() bool { return s.sigs.fin.IsSet() }

// SetManualFlush sets the ManualFlush option. It cannot be called concurrently
// with any sends or receives on the stream. Example use case:
//
//	flusher := stream.(interface{
//	    GetStream() drpc.Stream
//	}).GetStream().(interface{
//	    SetManualFlush(bool)
//	})
//
//	flusher.SetManualFlush(true)
//	err = stream.Send(&pb.Message{Request: "hello, "})
//	flusher.SetManualFlush(false)
//	if err != nil {
//	    return err
//	}
//
//	// the next send will send both messages in the same write
//	// to the underlying connection.
//	err = stream.Send(&pb.Message{Request: "world!"})
//	if err != nil {
//	    return err
//	}
func (s *Stream) SetManualFlush(mf bool) { s.opts.ManualFlush = mf }

//
// packet handler
//

// HandlePacket advances the stream state machine by inspecting the packet. It
// returns any major errors that should terminate the transport the stream is
// operating on.
func (s *Stream) HandlePacket(pkt drpcwire.Packet) (err error) {
	if pkt.ID.Stream != s.id.Stream {
		return nil
	}

	drpcopts.GetStreamStats(&s.opts.Internal).AddRead(uint64(len(pkt.Data)))

	if s.sigs.term.IsSet() {
		return nil
	}

	s.log("HANDLE", pkt.String)

	if pkt.Kind == drpcwire.KindMessage {
		s.pbuf.Put(pkt.Data)
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch pkt.Kind {
	case drpcwire.KindInvoke:
		err := drpc.ProtocolError.New("invoke on existing stream")
		s.terminate(err)
		return err

	case drpcwire.KindError:
		err := drpcwire.UnmarshalError(pkt.Data)
		s.sigs.send.Set(io.EOF) // in this state, gRPC returns io.EOF on send.
		s.terminate(err)
		return nil

	case drpcwire.KindCancel:
		err := context.Canceled
		s.sigs.cancel.Set(err)
		s.sigs.send.Set(io.EOF) // in this state, gRPC returns io.EOF on send.
		s.terminate(err)
		return nil

	case drpcwire.KindClose:
		s.sigs.recv.Set(io.EOF)
		s.pbuf.Close(io.EOF)
		s.terminate(drpc.ClosedError.New("remote closed the stream"))
		return nil

	case drpcwire.KindCloseSend:
		s.sigs.recv.Set(io.EOF)
		s.pbuf.Close(io.EOF)
		s.terminateIfBothClosed()
		return nil

	default:
		// ignore any unknown control packets for forwards compatibility
		if pkt.Control {
			return nil
		}

		err := drpc.InternalError.New("unknown packet kind: %s", pkt.Kind)
		s.terminate(err)
		return err
	}
}

//
// helpers
//

// checkFinished checks to see if the stream is terminated, and if so, sets the
// finished flag. This must be called after every read or write is complete, as
// well as when the stream becomes terminated.
func (s *Stream) checkFinished() {
	if s.sigs.term.IsSet() && s.write.Unlocked() && s.read.Unlocked() {
		// make the context done before the stream is seen as finished, so
		// that HoldContext never succeeds on a finished stream: a cancel
		// holding it would close the transport of a stream that finished.
		if s.ctxHold.CompareAndSwap(ctxFinish, ctxFinishing) {
			s.ctx.sig.Set(context.Canceled)
			s.ctxHold.Store(ctxDone)
		} else if s.ctxHold.Load() == ctxFinishing {
			// The winner is still closing Done. Let it publish fin.
			return
		}
		if s.sigs.fin.Set(nil) {
			// A send that starts now sees term and leaves the slot alone.
			if s.slot != nil {
				if cap(*s.slot) > maxPooled {
					*s.slot = nil
				}
				wbufPool.Put(s.slot)
				s.slot = nil
			}
			s.log("FIN", func() string { return "" })
			if s.fin != nil {
				s.fin <- struct{}{}
			}
			if s.task != nil {
				s.task.End()
			}
		}
	}
}

// checkCancelError will replace the error with one from the cancel signal if it
// is set. This is to prevent errors from reads/writes to a transport after it
// has been asynchronously closed due to context cancelation.
func (s *Stream) checkCancelError(err error) error {
	if s.sigs.cancel.IsSet() {
		return s.sigs.cancel.Err()
	}
	return err
}

// newFrameLocked bumps the internal message id and returns a frame. It must be
// called under a mutex.
func (s *Stream) newFrameLocked(kind drpcwire.Kind) drpcwire.Frame {
	s.id.Message++
	return drpcwire.Frame{ID: s.id, Kind: kind}
}

// sendPacketLocked sends the packet in a single write and flushes. It does not
// check for any conditions to stop it from writing and is meant for internal
// stream use to do things like signal errors or closes to the remote side.
func (s *Stream) sendPacketLocked(kind drpcwire.Kind, control bool, data []byte) (err error) {
	fr := s.newFrameLocked(kind)
	fr.Data = data
	fr.Control = control
	fr.Done = true

	drpcopts.GetStreamStats(&s.opts.Internal).AddWritten(uint64(len(data)))
	s.log("SEND", fr.String)

	if err := s.wr.WriteFrame(fr); err != nil {
		return errs.Wrap(err)
	}
	if err := s.wr.Flush(); err != nil {
		return errs.Wrap(err)
	}
	return nil
}

// terminateIfBothClosed is a helper to terminate the stream if both sides have
// issued a CloseSend.
func (s *Stream) terminateIfBothClosed() {
	if s.sigs.send.IsSet() && s.sigs.recv.IsSet() {
		s.terminate(termBothClosed)
	}
}

// terminate marks the stream as terminated with the given error. It also marks
// the stream as finished if no writes are happening at the time of the call.
func (s *Stream) terminate(err error) {
	s.sigs.send.Set(err)
	s.sigs.recv.Set(err)
	s.sigs.term.Set(err)
	s.pbuf.Close(err)
	s.checkFinished()
}

//
// raw read/write
//

// RawWrite sends the data bytes with the given kind.
func (s *Stream) RawWrite(kind drpcwire.Kind, data []byte) (err error) {
	defer s.checkFinished()
	s.write.Lock()
	defer s.write.Unlock()

	return s.rawWriteLocked(kind, data)
}

// rawWriteLocked does the body of RawWrite assuming the caller is holding the
// appropriate locks.
func (s *Stream) rawWriteLocked(kind drpcwire.Kind, data []byte) (err error) {
	fr := s.newFrameLocked(kind)
	n := s.opts.SplitSize

	for {
		// read the send signal once: a cancel can set it at any time.
		if err, ok := s.sigs.send.Get(); ok {
			// a canceled stream reports io.EOF on send so that the caller
			// receives to learn why, but before the invoke is written the
			// caller has no stream to receive on, so report the cancel.
			if kind == drpcwire.KindInvoke || kind == drpcwire.KindInvokeMetadata {
				return s.checkCancelError(err)
			}
			return err
		}

		switch {
		case s.sigs.term.IsSet():
			return s.sigs.term.Err()
		case s.sigs.stop.IsSet():
			return s.sigs.stop.Err()
		}

		fr.Data, data = drpcwire.SplitData(data, n)
		fr.Done = len(data) == 0

		drpcopts.GetStreamStats(&s.opts.Internal).AddWritten(uint64(len(fr.Data)))
		s.log("SEND", fr.String)

		if err := s.wr.WriteFrame(fr); err != nil {
			return s.checkCancelError(errs.Wrap(err))
		} else if fr.Done {
			if kind == drpcwire.KindInvoke {
				s.sigs.invoke.Set(nil)
			}
			return nil
		}
	}
}

// RawFlush flushes any buffers of data.
func (s *Stream) RawFlush() (err error) {
	defer s.checkFinished()
	s.write.Lock()
	defer s.write.Unlock()

	return s.rawFlushLocked()
}

// rawFlushLocked checks for any conditions that should cause a flush to not
// happen and then issues the flush. It assumes the caller is holding the
// appropriate locks.
func (s *Stream) rawFlushLocked() (err error) {
	if s.wr.Empty() {
		return nil
	}

	switch {
	case s.sigs.cancel.IsSet():
		return s.sigs.cancel.Err()
	case s.sigs.send.IsSet():
		return s.sigs.send.Err()
	case s.sigs.term.IsSet():
		return s.sigs.term.Err()
	case s.sigs.stop.IsSet():
		return s.sigs.stop.Err()
	}

	s.log("FLUSH", func() string { return "" })

	return s.checkCancelError(errs.Wrap(s.wr.Flush()))
}

func (s *Stream) checkRecvFlush() (err error) {
	s.flush.Do(func() { err = s.RawFlush() })
	if err == nil && s.opts.ManualFlush && !s.wr.Empty() {
		err = s.RawFlush()
	}

	// once sending is over, as when the remote sent an error, nothing waits
	// on the flush, so receive what the remote sent instead of failing.
	if err != nil && s.sigs.send.IsSet() {
		return nil
	}
	return err
}

// RawRecv returns the raw bytes received for a message.
func (s *Stream) RawRecv() (data []byte, err error) {
	if err := s.checkRecvFlush(); err != nil {
		return nil, err
	}

	defer s.checkFinished()
	s.read.Lock()
	defer s.read.Unlock()

	data, err = s.pbuf.Get()
	if err != nil {
		return nil, err
	}
	data = append([]byte(nil), data...)
	s.pbuf.Done()

	return data, nil
}

//
// msg read/write
//

var wbufPool = sync.Pool{New: func() any { return new([]byte) }}

// maxPooled bounds the marshal buffers shared between streams. A stream
// keeps a larger encoder result for its own later sends, but drops it
// when returning the slot.
const maxPooled = 4 << 10

// takeWbuf returns scratch for the next send.
func (s *Stream) takeWbuf() []byte {
	if s.slot == nil {
		s.slot = wbufPool.Get().(*[]byte)
	}
	return *s.slot
}

// keepWbuf retains the encoder's output for the next send unless it is
// part of msg or over MaximumBufferSize. A pooled size is always kept.
func (s *Stream) keepWbuf(msg drpc.Message, data []byte) {
	limit := s.opts.MaximumBufferSize
	if limit > 0 {
		limit = max(limit, maxPooled)
	}
	if drpcbuf.Reusable(msg, data, limit) {
		*s.slot = data[:0]
	}
}

// MsgSend marshals the message with the encoding, writes it, and flushes.
func (s *Stream) MsgSend(msg drpc.Message, enc drpc.Encoding) (err error) {
	s.flush.Do(func() {})

	defer s.checkFinished()
	s.write.Lock()
	defer s.write.Unlock()

	// rawWriteLocked releases its references to the payload before
	// returning, even with ManualFlush. The next send can safely reuse the
	// buffer.
	// A terminated stream may have returned its slot already. Otherwise it
	// can't finish while we hold the write lock.
	var buf []byte
	reuse := !s.sigs.term.IsSet()
	if reuse {
		buf = s.takeWbuf()
	}
	data, err := drpcenc.MarshalAppend(msg, enc, buf[:0])
	if err != nil {
		return errs.Wrap(err)
	}
	err = s.rawWriteLocked(drpcwire.KindMessage, data)
	if reuse {
		s.keepWbuf(msg, data)
	}
	if err != nil {
		return err
	}
	if !s.opts.ManualFlush {
		return s.rawFlushLocked()
	}
	return nil
}

// MsgRecv recives some message data and unmarshals it with enc into msg.
func (s *Stream) MsgRecv(msg drpc.Message, enc drpc.Encoding) (err error) {
	if err := s.checkRecvFlush(); err != nil {
		return err
	}

	defer s.checkFinished()
	s.read.Lock()
	defer s.read.Unlock()

	data, err := s.pbuf.Get()
	if err != nil {
		return err
	}
	err = enc.Unmarshal(data, msg)
	s.pbuf.Done()

	return err
}

//
// terminal messages
//

var (
	sendClosed     = drpc.Error.New("send closed")
	termError      = drpc.Error.New("stream terminated by sending error")
	termClosed     = drpc.Error.New("stream terminated by sending close")
	termBothClosed = drpc.Error.New("stream terminated by both issuing close send")
)

// SendError terminates the stream and sends the error to the remote. It is a
// no-op if the stream is already terminated.
func (s *Stream) SendError(serr error) (err error) {
	s.log("CALL", func() string { return fmt.Sprintf("SendError(%v)", serr) })

	s.mu.Lock()
	if s.sigs.term.IsSet() {
		s.mu.Unlock()
		return nil
	}

	defer s.checkFinished()
	s.write.Lock()
	defer s.write.Unlock()

	if err, ok := s.sigs.stop.Get(); ok {
		s.mu.Unlock()
		return err
	}

	s.sigs.send.Set(io.EOF) // in this state, gRPC returns io.EOF on send.
	s.terminate(termError)
	s.mu.Unlock()

	return s.checkCancelError(s.sendPacketLocked(drpcwire.KindError, false, drpcwire.MarshalError(serr)))
}

// Invoked returns true once an invoke packet has been fully written on the
// stream. Anything written to the transport after that, such as a cancel, is
// guaranteed to reach the remote after the invoke that creates its stream.
func (s *Stream) Invoked() bool { return s.sigs.invoke.IsSet() }

// HoldContext keeps the stream context from being done when the stream
// finishes, until ReleaseContext is called. It returns false if the context is
// already done, which means the stream already finished. It lets whoever is
// canceling the stream keep anything that waits on the context, such as a
// connection pool, from reusing the transport while the cancel may still close
// it.
func (s *Stream) HoldContext() bool {
	return s.ctxHold.CompareAndSwap(ctxFinish, ctxHeld)
}

// ReleaseContext makes a context held by HoldContext done. It should be called
// once the stream has finished.
func (s *Stream) ReleaseContext() {
	if s.ctxHold.CompareAndSwap(ctxHeld, ctxDone) {
		s.ctx.sig.Set(context.Canceled)
	}
}

// StopWrites causes any writes or flushes that have not yet started to fail
// with err, and makes an in-progress write stop before its next frame.
// CloseSend and SendError fail with err too, without sending anything, so that
// the remote cannot mistake a stream that was cut short for one that finished.
// Close sends nothing either, but returns nil as it does on a canceled stream.
// It does not terminate the stream or send anything to the remote. It is used
// to let a write that is already in flight finish before a soft cancel without
// new writes taking its place. A nil err is replaced with context.Canceled, so
// that a stopped write never reports success.
func (s *Stream) StopWrites(err error) {
	s.log("CALL", func() string { return fmt.Sprintf("StopWrites(%v)", err) })

	if err == nil {
		err = context.Canceled
	}
	s.sigs.stop.Set(err)
}

// SendCancel transitions the stream into the canceled state with err, or
// context.Canceled if err is nil, and sends a cancel error to the remote side
// for a soft cancel. It is a no-op if the stream is already terminated. It
// returns true for busy if writes are already blocked and a hard cancel is
// required.
func (s *Stream) SendCancel(err error) (busy bool, _ error) {
	s.log("CALL", func() string { return "SendCancel()" })

	if err == nil {
		err = context.Canceled
	}

	if !s.mu.TryLock() { // if we can't inspect if writes are happening, hard cancel.
		return true, nil
	}

	if !s.write.TryLock() { // if writes are happening, then we have to do a hard cancel.
		s.mu.Unlock()
		return true, nil
	}
	defer s.checkFinished()
	defer s.write.Unlock()

	if s.sigs.term.IsSet() {
		s.mu.Unlock()
		return false, nil
	}

	s.sigs.send.Set(io.EOF) // in this state, gRPC returns io.EOF on send.
	s.terminate(err)
	s.mu.Unlock()

	return false, s.checkCancelError(s.sendPacketLocked(drpcwire.KindCancel, true, nil))
}

// Close terminates the stream and sends that the stream has been closed to the
// remote. It is a no-op if the stream is already terminated or its writes have
// been stopped.
func (s *Stream) Close() (err error) {
	s.log("CALL", func() string { return "Close()" })

	s.mu.Lock()
	if s.sigs.term.IsSet() {
		s.mu.Unlock()
		return nil
	}

	defer s.checkFinished()
	s.write.Lock()
	defer s.write.Unlock()

	// a stopped stream is about to be canceled, so this reports no error,
	// the same as a Close that comes after the cancel.
	if s.sigs.stop.IsSet() {
		s.mu.Unlock()
		return nil
	}

	s.terminate(termClosed)

	// the remote creates a stream only when its invoke arrives, and waits
	// forever for a stream that a Close names but no invoke ever creates. a
	// client stream that was never invoked is closed locally only.
	if drpcopts.GetStreamKind(&s.opts.Internal) == "cli" && !s.sigs.invoke.IsSet() {
		s.mu.Unlock()
		return nil
	}

	s.mu.Unlock()

	return s.checkCancelError(s.sendPacketLocked(drpcwire.KindClose, false, nil))
}

// CloseSend informs the remote that no more messages will be sent. If the remote has
// also already issued a CloseSend, the stream is terminated. It is a no-op if the
// stream already has sent a CloseSend or if it is terminated.
func (s *Stream) CloseSend() (err error) {
	s.log("CALL", func() string { return "CloseSend()" })

	s.mu.Lock()
	if s.sigs.send.IsSet() || s.sigs.term.IsSet() {
		s.mu.Unlock()
		return nil
	}

	defer s.checkFinished()
	s.write.Lock()
	defer s.write.Unlock()

	if err, ok := s.sigs.stop.Get(); ok {
		s.mu.Unlock()
		return err
	}

	s.sigs.send.Set(sendClosed)
	s.terminateIfBothClosed()
	s.mu.Unlock()

	return s.checkCancelError(s.sendPacketLocked(drpcwire.KindCloseSend, false, nil))
}

// Cancel transitions the stream into a state where all writes to the transport will return
// the provided error, and terminates the stream. It is a no-op if the stream is already
// finished, and returns a boolean indicating if that was the case. A nil err is replaced
// with context.Canceled, so that operations on the canceled stream never report success.
func (s *Stream) Cancel(err error) bool {
	s.log("CALL", func() string { return fmt.Sprintf("Cancel(%v)", err) })

	if err == nil {
		err = context.Canceled
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.cancelLocked(err)
}

// TryCancel is like Cancel but does not wait for the stream mutex, which a
// Close or CloseSend holds while waiting on a write. If the mutex is held, it
// only records err so that operations failing because the transport closes
// report err instead, and it returns false for ok. The caller must then close
// the transport, which unblocks the write, and call Cancel. A nil err is
// replaced with context.Canceled, so that those operations never report
// success.
func (s *Stream) TryCancel(err error) (finished, ok bool) {
	s.log("CALL", func() string { return fmt.Sprintf("TryCancel(%v)", err) })

	if err == nil {
		err = context.Canceled
	}
	if !s.mu.TryLock() {
		s.sigs.cancel.Set(err)
		return s.IsFinished(), false
	}
	defer s.mu.Unlock()

	return s.cancelLocked(err), true
}

// cancelLocked does the body of Cancel assuming the caller holds the mutex.
func (s *Stream) cancelLocked(err error) bool {
	if s.IsFinished() {
		return true
	}

	s.sigs.cancel.Set(err)
	s.sigs.send.Set(io.EOF) // in this state, gRPC returns io.EOF on send.
	s.terminate(err)
	return false
}
