----------------------------- MODULE ConnClient -----------------------------
(***************************************************************************)
(* The caller: NewClientStream, Invoke and NewStream, Stream.Close from    *)
(* the caller or another goroutine, the caller's context, and the flushes  *)
(* of the client's writer.                                                 *)
(***************************************************************************)
EXTENDS ConnBase

\* Most client steps change the caller, its stream and the writer's buffer.
Step(c, s, w) ==
    /\ cl' = c /\ st' = s /\ c2s' = w
    /\ UNCHANGED <<mg, sv, tport, s2c, aborted>>

-----------------------------------------------------------------------------
(* starting a stream *)

\* NewClientStream, run by the caller of stream cl.nxt. Without Concurrent
\* it starts once the previous call returned; with it, from another
\* goroutine while the previous call still runs.
WaitBegin ==
    /\ wt.pc = "none"
    /\ cl.nxt <= NS
    /\ IF Concurrent /\ ~UsePool THEN TRUE ELSE cl.pc = StartPc
    /\ wt' = [wt EXCEPT !.pc = "sem", !.ctx = FALSE]
    /\ UNCHANGED <<cl, st, mg, sv, env, tport, c2s, s2c, aborted>>

WaitCtxCancel ==
    /\ wt.pc /= "none"
    /\ ~wt.ctx
    /\ wt' = [wt EXCEPT !.ctx = TRUE]
    /\ UNCHANGED <<cl, st, mg, sv, env, tport, c2s, s2c, aborted>>

\* The call fails before it has a stream: "nostart" if the manager is
\* terminated, "ctx" if its context was canceled. Through the pool, the
\* call puts the conn it took back.
WaitFail(r, releaseSem) ==
    /\ cl' = [cl EXCEPT !.res[cl.nxt] = r, !.nxt = @ + 1,
                        !.pc = IF cl.pc = StartPc
                               THEN (IF cl.nxt + 1 > NS THEN "end" ELSE "start")
                               ELSE @]
    /\ aborted' = IF r = "ctx" THEN [aborted EXCEPT ![cl.nxt] = "ctx"]
                  ELSE aborted
    /\ wt' = [wt EXCEPT !.pc = "none", !.sem = IF releaseSem THEN FALSE ELSE @]
    /\ env' = IF UsePool THEN [env EXCEPT !.pooled = (tport = "open"), !.mon = 0]
              ELSE env
    /\ UNCHANGED <<st, mg, sv, tport, c2s, s2c>>

\* acquireSemaphore: fails on a terminated manager or a canceled context;
\* otherwise takes the semaphore once manageStream released it.
WaitSem ==
    /\ wt.pc = "sem"
    /\ \/ tport = "closed" /\ WaitFail("nostart", FALSE)
       \/ tport = "open" /\ wt.ctx /\ WaitFail("ctx", FALSE)
       \/ /\ tport = "open" /\ ~wt.sem
          /\ wt' = [wt EXCEPT !.sem = TRUE, !.pc = "prev"]
          /\ UNCHANGED <<cl, st, mg, sv, env, tport, c2s, s2c, aborted>>

\* waitForPreviousStream: the previous stream must be finished. Failing
\* releases the semaphore.
WaitPrev ==
    /\ wt.pc = "prev"
    /\ \/ tport = "closed" /\ WaitFail("nostart", TRUE)
       \/ wt.ctx /\ WaitFail("ctx", TRUE)
       \/ /\ cl.cur = 0 \/ st.fin
          /\ wt' = [wt EXCEPT !.pc = "streams"]
          /\ UNCHANGED <<cl, st, mg, sv, env, tport, c2s, s2c, aborted>>

\* newStream: waits, ignoring the context, until manageStream for the
\* previous stream returned and released its context, then hands the new
\* stream to manageStream. The caller runs it once the previous call is
\* done. Writer.Reset drops what the previous stream left buffered.
WaitStreams ==
    /\ wt.pc = "streams"
    /\ \/ tport = "closed" /\ WaitFail("nostart", FALSE)
       \/ /\ tport = "open"
          /\ mg.pc = "idle"
          /\ IF cl.cur = 0 THEN TRUE ELSE mg.hold[cl.cur] /= "held"
          /\ mg.rpc /= "holding"
          /\ cl.pc = StartPc
          /\ \E m \in ClientModes, w \in FirstWrites :
                cl' = [cl EXCEPT !.mode = m,
                                 !.closer = IF Closer /\ m = "stream"
                                            THEN "idle" ELSE "done",
                                 !.pc = IF m = "invoke" THEN "marshal" ELSE w,
                                 !.cur = cl.nxt, !.nxt = @ + 1,
                                 !.err = "none", !.rres = "none",
                                 !.frame = 0, !.msgn = 0, !.ctx = wt.ctx]
          /\ aborted' = IF wt.ctx THEN [aborted EXCEPT ![cl.nxt] = "ctx"]
                        ELSE aborted
          /\ st' = NewSt
          /\ mg' = [mg EXCEPT !.pc = "wait", !.rg = "none"]
          /\ wt' = [wt EXCEPT !.pc = "none"]
          /\ c2s' = SelectSeq(c2s, IsFl)
          /\ UNCHANGED <<sv, env, tport, s2c>>

Waiter == WaitBegin \/ WaitSem \/ WaitPrev \/ WaitStreams

\* Invoke marshals the request after NewClientStream, so a marshal error
\* returns through the deferred Close of a stream that was never invoked.
Marshal ==
    /\ cl.pc = "marshal"
    /\ \/ /\ \E w \in FirstWrites : cl' = Go(cl, w)
          /\ UNCHANGED aborted
       \/ /\ MarshalFail
          /\ cl' = Go(Result(cl, "marshal"), "closeMu")
          /\ aborted' = Abort("marshal")
    /\ UNCHANGED <<st, mg, sv, tport, c2s, s2c>>

-----------------------------------------------------------------------------
(* writes: a write takes the write mutex and checks the signals, then      *)
(* appends to the writer's buffer; the signals are checked again between   *)
(* frames. A flush holds the write mutex until the buffer is on the wire.  *)

\* Take the write mutex and go to next, or fail with c.
WriteLock(next, c) ==
    /\ st.wlock = "none"
    /\ IF SigErr = "none"
       THEN Step(next, [st EXCEPT !.wlock = "client"], c2s)
       ELSE Step(c, Fin(st), c2s)

\* Writer.WriteFrame appends p and the write is done with (c, s), unless
\* the buffer fills and the write flushes it first, at flushPc. AutoFlush
\* lets any write fill it.
Write(p, c, s, flushPc) ==
    \/ Step(c, s, Append(c2s, p))
    \/ AutoFlush /\ Step(Go(cl, flushPc), st, Append(c2s, p))

\* A flush in progress ends with (c, s) once every buffered packet is on
\* the wire, or fails with fail once the transport is closed.
FlushEnds(c, s, fail) ==
    \/ tport = "open" /\ WEmpty /\ Step(c, s, c2s)
    \/ tport = "closed" /\ Step(fail, Unlock(st), c2s)

MetaLock ==
    cl.pc = "metaLock" /\ WriteLock(Go(cl, "metaWrite"), SetupFail(cl, SetupSigErr))

MetaWrite ==
    cl.pc = "metaWrite"
    /\ Write(BPkt("Meta", TRUE), Go(cl, "invLock"), Unlock(st), "metaFlush")

MetaFlush ==
    cl.pc = "metaFlush"
    /\ FlushEnds(Go(cl, "invLock"), Unlock(st), SetupFail(cl, WriteFail))

InvLock ==
    cl.pc = "invLock" /\ WriteLock(Go(cl, "invWrite"), SetupFail(cl, SetupSigErr))

\* The invoke counts as written, for Stream.Invoked, once WriteFrame returned.
Invoked == Unlock([st EXCEPT !.invoked = TRUE])

InvWrite ==
    cl.pc = "invWrite"
    /\ Write(BPkt("Invoke", TRUE), Go(cl, "msgLock"), Invoked, "invFlush")

InvFlush ==
    cl.pc = "invFlush"
    /\ FlushEnds(Go(cl, "msgLock"), Invoked, SetupFail(cl, WriteFail))

MsgLock ==
    cl.pc = "msgLock"
    /\ WriteLock(Go([cl EXCEPT !.frame = 0], "msgFrame"), SendFail(cl, SigErr))

LastFrame == cl.frame + 1 = Frames
MsgSendFlushes == cl.mode = "stream" /\ ~ManualFlush

\* After c.msgn messages: the next one, or CloseSend.
AfterMsg(c) == Go(c, IF c.msgn < NumMsgs THEN "msgLock" ELSE "csMu")

\* A frame was written. After the last, MsgSend flushes unless ManualFlush;
\* Invoke's RawWrite does not. Between frames the signals are checked again.
FrameDoneC ==
    IF LastFrame
    THEN LET c == [cl EXCEPT !.frame = 0, !.msgn = @ + 1]
         IN IF MsgSendFlushes THEN Go(c, "msgFlushChk") ELSE AfterMsg(c)
    ELSE LET c == [cl EXCEPT !.frame = @ + 1]
         IN IF SigErr = "none" THEN Go(c, "msgFrame") ELSE SendFail(c, SigErr)

\* ... keeping the write mutex for the flush or the next frame.
FrameDoneS ==
    IF (LastFrame /\ MsgSendFlushes) \/ (~LastFrame /\ SigErr = "none")
    THEN st ELSE Unlock(st)

MsgFrame ==
    cl.pc = "msgFrame"
    /\ Write(BPkt("Msg", LastFrame), FrameDoneC, FrameDoneS, "frameFlush")

FrameFlush ==
    cl.pc = "frameFlush"
    /\ FlushEnds(FrameDoneC, FrameDoneS, SendFail(cl, WriteFail))

\* rawFlushLocked: nothing to do on an empty buffer; otherwise fail on a
\* recorded cancel or the other signals, else flush.
FlushSigErr == IF st.cancel THEN "ctx" ELSE SigErr

MsgFlushChk ==
    /\ cl.pc = "msgFlushChk"
    /\ IF WEmpty THEN Step(AfterMsg(cl), Unlock(st), c2s)
       ELSE IF FlushSigErr /= "none"
       THEN Step(SendFail(cl, FlushSigErr), Unlock(st), c2s)
       ELSE Step(Go(cl, "msgFlush"), st, c2s)

MsgFlush ==
    cl.pc = "msgFlush"
    /\ FlushEnds(AfterMsg(cl), Unlock(st), SendFail(cl, WriteFail))

\* CloseSend: lock mu; a terminated or send-closed stream returns nil.
CsMu ==
    /\ cl.pc = "csMu"
    /\ st.mu = "none"
    /\ IF st.send /= "none" \/ st.term
       THEN Step(Go(cl, "recvLock"), st, c2s)
       ELSE Step(Go(cl, "csLock"), [st EXCEPT !.mu = "client"], c2s)

\* ... wait for the write mutex holding mu; a stopped stream fails with the
\* context error, otherwise mark send closed (terminating if the remote
\* already closed its side), release mu and buffer the CloseSend.
CsLock ==
    /\ cl.pc = "csLock"
    /\ st.wlock = "none"
    /\ IF st.stop
       THEN Step(SendFail(cl, "ctx"), Fin([st EXCEPT !.mu = "none"]), c2s)
       ELSE LET s == [st EXCEPT !.mu = "none", !.wlock = "client",
                                !.sendClosed = TRUE]
            IN /\ st.recvClosed => st.pbuf /= "held"
               /\ Step(Go(cl, "csWrite"),
                       IF st.recvClosed THEN Term(s, "closed", "eof", "clean")
                       ELSE [s EXCEPT !.send = "closed"],
                       Append(c2s, BPkt("CloseSend", TRUE)))

\* sendPacketLocked flushes the whole buffer.
CsWrite ==
    cl.pc = "csWrite"
    /\ FlushEnds(Go(cl, "recvLock"), Unlock(st), SendFail(cl, WriteFail))

-----------------------------------------------------------------------------
(* MsgRecv: checkRecvFlush, then take the read mutex, wait for a message   *)
(* or the closed buffer, release the mutex and run checkFinished.          *)

\* checkRecvFlush: Invoke's first receive, and with ManualFlush every
\* receive, flushes what is still buffered (RawFlush). With RecvFlushFix, a
\* flush error once sending is over is ignored, so the receive reports what
\* the remote sent.
RecvFlushes == cl.mode = "invoke" \/ ManualFlush

RecvFlushFail(e) ==
    IF RecvFlushFix /\ st.send /= "none" THEN Go(cl, "recvRead")
    ELSE Returned(Result(cl, e))

RecvLock ==
    /\ cl.pc = "recvLock"
    /\ IF ~RecvFlushes
       THEN Step(Go(cl, "recvRead"), st, c2s)
       ELSE /\ st.wlock = "none"
            /\ IF WEmpty THEN Step(Go(cl, "recvRead"), Fin(st), c2s)
               ELSE IF FlushSigErr /= "none"
               THEN Step(RecvFlushFail(FlushSigErr), Fin(st), c2s)
               ELSE Step(Go(cl, "recvFlush"), [st EXCEPT !.wlock = "client"], c2s)

RecvFlush ==
    cl.pc = "recvFlush"
    /\ FlushEnds(Go(cl, "recvRead"), Unlock(st), RecvFlushFail(WriteFail))

RecvRead ==
    cl.pc = "recvRead" /\ Step(Go(cl, "recvGet"), [st EXCEPT !.rlock = TRUE], c2s)

\* Get marks a message held while it is unmarshaled; Done releases it.
RecvGet ==
    /\ cl.pc = "recvGet"
    /\ st.pbuf \in {"set", "closed"}
    /\ IF st.pbuf = "set"
       THEN Step([cl EXCEPT !.rres = "ok", !.pc = "recvHeld"],
                 [st EXCEPT !.pbuf = "held"], c2s)
       ELSE Step([cl EXCEPT !.rres = st.pbErr, !.pc = "recvDone"], st, c2s)

RecvUnmarshal ==
    cl.pc = "recvHeld" /\ Step(Go(cl, "recvDone"), [st EXCEPT !.pbuf = "empty"], c2s)

\* Invoke after a failed send returns the receive error, or the send error
\* if the receive succeeded.
RecvDone ==
    /\ cl.pc = "recvDone"
    /\ Step(Returned(Result(cl, IF cl.mode = "invoke" /\ cl.err /= "none"
                                   /\ cl.rres = "ok"
                                THEN cl.err ELSE cl.rres)),
            Fin([st EXCEPT !.rlock = FALSE]), c2s)

-----------------------------------------------------------------------------
(* Stream.Close, from Invoke's defer (client) or another goroutine         *)
(* (closer): lock mu, return if terminated; wait for the write mutex       *)
(* holding mu; return if stopped; else terminate, release mu, write Close. *)

CloseMu(who) == IF st.term THEN st ELSE [st EXCEPT !.mu = who]

\* With the fix, a stream never invoked is closed locally: the remote has no
\* stream for a Close to go to and would wait for one forever.
CloseSkipsWrite == st.stop \/ (InvokedCloseFix /\ ~st.invoked)

CloseLockReady == st.wlock = "none" /\ (~st.stop => st.pbuf /= "held")

CloseLockSt(who) ==
    LET s == [st EXCEPT !.mu = "none"]
    IN IF st.stop THEN Fin(s)
       ELSE LET t == Term(s, "closed", "closed", "local")
            IN IF CloseSkipsWrite THEN Fin(t) ELSE [t EXCEPT !.wlock = who]

CloseLockWire == IF CloseSkipsWrite THEN c2s ELSE Append(c2s, BPkt("Close", TRUE))

\* The flush of the Close; nothing checks its error.
CloseWriteReady == tport = "closed" \/ WEmpty

ClientCloseMu ==
    /\ cl.pc = "closeMu"
    /\ st.mu = "none"
    /\ Step(Go(cl, IF st.term THEN NextStream(cl) ELSE "closeLock"),
            CloseMu("client"), c2s)

ClientCloseLock ==
    /\ cl.pc = "closeLock"
    /\ CloseLockReady
    /\ Step(Go(cl, IF CloseSkipsWrite THEN NextStream(cl) ELSE "closeWrite"),
            CloseLockSt("client"), CloseLockWire)

\* Invoke combines the error of its deferred Close into what it returns: a
\* recorded cancel, even after a successful flush (checkCancelError), or a
\* Close that cannot be flushed fails a call that had succeeded. An error
\* already returned is kept, as errs.Is still matches it.
CloseResult(c) ==
    IF c.res[c.cur] /= "ok" THEN c
    ELSE IF st.cancel THEN Result(c, "ctx")
    ELSE IF WEmpty THEN c
    ELSE Result(c, "closed")

ClientCloseWrite ==
    /\ cl.pc = "closeWrite"
    /\ CloseWriteReady
    /\ LET c == CloseResult(cl)
       IN Step(Go(c, NextStream(c)), Unlock(st), c2s)

Client == Marshal \/ MetaLock \/ MetaWrite \/ MetaFlush \/ InvLock \/ InvWrite
          \/ InvFlush \/ MsgLock \/ MsgFrame \/ FrameFlush \/ MsgFlushChk
          \/ MsgFlush \/ CsMu \/ CsLock \/ CsWrite \/ RecvLock \/ RecvFlush
          \/ RecvRead \/ RecvGet \/ RecvUnmarshal \/ RecvDone
          \/ ClientCloseMu \/ ClientCloseLock \/ ClientCloseWrite

Closing(pc) == [cl EXCEPT !.closer = pc]

\* The caller only has the stream once NewStream wrote the invoke.
CloserStart ==
    /\ cl.closer = "idle"
    /\ st.invoked
    /\ cl' = Closing("mu")
    /\ aborted' = IF st.fin THEN aborted ELSE Abort("closer")
    /\ UNCHANGED <<st, mg, sv, tport, c2s, s2c>>

CloserMu ==
    /\ cl.closer = "mu"
    /\ st.mu = "none"
    /\ Step(Closing(IF st.term THEN "done" ELSE "lock"), CloseMu("closer"), c2s)

CloserLock ==
    /\ cl.closer = "lock"
    /\ CloseLockReady
    /\ Step(Closing(IF CloseSkipsWrite THEN "done" ELSE "write"),
            CloseLockSt("closer"), CloseLockWire)

CloserWrite ==
    /\ cl.closer = "write"
    /\ CloseWriteReady
    /\ Step(Closing("done"), Unlock(st), c2s)

CloserRun == CloserMu \/ CloserLock \/ CloserWrite

-----------------------------------------------------------------------------
(* the caller's context: may be canceled at any time, including after the *)
(* stream finished, which is what pooled callers do.                       *)

\* A cancel before the stream finished aborts it. One after is what pooled
\* callers do once the stream context is done, and must be harmless.
CtxCancel ==
    /\ cl.cur >= 1
    /\ ~cl.ctx
    /\ cl' = [cl EXCEPT !.ctx = TRUE]
    /\ aborted' = IF st.fin THEN aborted ELSE Abort("ctx")
    /\ UNCHANGED <<st, mg, sv, tport, c2s, s2c>>

-----------------------------------------------------------------------------
(* the writer *)

\* The transport write of a flush in progress puts buffered packets on the
\* wire one at a time, as the remote makes room.
Flushing ==
    \/ cl.pc \in {"metaFlush", "invFlush", "frameFlush", "msgFlush",
                  "recvFlush", "csWrite", "closeWrite"}
    \/ cl.closer = "write" \/ mg.rg = "write"

WireFlush ==
    /\ Flushing /\ tport = "open" /\ ~WEmpty /\ NumFl < WireCap
    /\ c2s' = [c2s EXCEPT ![NumFl + 1].fl = TRUE]
    /\ UNCHANGED <<cl, st, mg, sv, tport, s2c, aborted>>

=============================================================================
