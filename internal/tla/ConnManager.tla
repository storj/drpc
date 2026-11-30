---------------------------- MODULE ConnManager -----------------------------
(***************************************************************************)
(* The client manager: manageStream, with the SendCancel retry goroutine,  *)
(* and manageReader.                                                       *)
(***************************************************************************)
EXTENDS ConnBase

\* Most manager steps change the manager, the stream, the transport and the
\* writer's buffer.
MStep(m, s, t, w) ==
    /\ mg' = m /\ st' = s /\ tport' = t /\ c2s' = w
    /\ UNCHANGED <<cl, sv, s2c, aborted>>

Mgr(pc) == [mg EXCEPT !.pc = pc]

\* cancelLocked: record the cancel and terminate; the caller checks that
\* the stream is not finished and st.pbuf /= "held".
Canceled(s) == Fin(Term([s EXCEPT !.cancel = TRUE], "eof", "ctx", "manager"))

-----------------------------------------------------------------------------
(* manageStream *)

\* case <-m.sigs.term.Signal(): stream.Cancel(err), which blocks on mu.
MgrTerm ==
    /\ mg.pc = "wait"
    /\ tport = "closed"
    /\ MStep(Mgr("cancelLock"), st, tport, c2s)

\* case <-m.sfin: the stream finished.
MgrFin ==
    /\ mg.pc \in {"wait", "waitfin"}
    /\ st.sfin = 1
    /\ st' = [st EXCEPT !.sfin = 0]
    /\ mg' = Mgr("idle")
    /\ wt' = [wt EXCEPT !.sem = IF wt.early THEN @ ELSE FALSE, !.early = FALSE]
    /\ UNCHANGED <<cl, sv, env, tport, c2s, s2c, aborted>>

\* case <-ctx.Done(), guard: a finished stream needs no cancel.
MgrCtxFinished ==
    /\ mg.pc = "wait"
    /\ cl.ctx
    /\ FinishedGuard /\ ~HoldCtx /\ st.fin
    /\ MStep(Mgr("waitfin"), st, tport, c2s)

\* case <-ctx.Done() with HoldCtx: HoldContext fails if the context is
\* already done, so the stream finished and needs no cancel.
MgrHold ==
    /\ HoldCtx
    /\ mg.pc = "wait"
    /\ cl.ctx
    /\ mg.hold[cl.cur] = "none"
    /\ mg' = IF st.fin THEN Mgr("waitfin")
             ELSE [mg EXCEPT !.hold[cl.cur] = "held"]
    /\ UNCHANGED <<cl, st, sv, wt, env, tport, c2s, s2c, aborted>>

\* ReleaseContext as manageStream returns, before the next stream starts.
MgrRelease ==
    /\ mg.pc = "idle"
    /\ cl.cur >= 1 /\ mg.hold[cl.cur] = "held"
    /\ mg' = [mg EXCEPT !.hold[cl.cur] = "released"]
    /\ UNCHANGED <<cl, st, sv, wt, env, tport, c2s, s2c, aborted>>

\* With HoldCtx, the cancel only proceeds once HoldContext succeeded.
CtxNeedsCancel ==
    /\ cl.ctx
    /\ IF HoldCtx THEN mg.hold[cl.cur] = "held" ELSE ~(FinishedGuard /\ st.fin)

UseSoft == SoftCancel /\ (~CheckInvoked \/ st.invoked)

\* Soft cancel: release the semaphore for the next stream; with a grace
\* period, StopWrites first, then retry SendCancel.
MgrSoftStart ==
    /\ mg.pc = "wait"
    /\ CtxNeedsCancel
    /\ UseSoft
    /\ st' = [st EXCEPT !.stop = @ \/ Grace]
    /\ mg' = Mgr("softTry")
    /\ wt' = [wt EXCEPT !.sem = FALSE, !.early = TRUE]
    /\ UNCHANGED <<cl, sv, env, tport, c2s, s2c, aborted>>

\* SendCancel when neither mutex is held: no-op if terminated, otherwise
\* terminate, release mu and keep the write mutex for the cancel write,
\* which the retry goroutine flushes.
MgrSoftTry ==
    /\ mg.pc = "softTry"
    /\ st.mu = "none" /\ st.wlock = "none"
    /\ IF st.term
       THEN MStep(Mgr("cancelLock"), Fin(st), tport, c2s)
       ELSE /\ st.pbuf /= "held"
            /\ MStep([mg EXCEPT !.pc = "softWait", !.rg = "write"],
                     [Term(st, "eof", "ctx", "manager") EXCEPT !.wlock = "mgr"],
                     tport, Append(c2s, BPkt("Cancel", TRUE)))

\* SendCancel reports busy and there is no grace to wait out: hard cancel.
\* With the fix, stream.TryCancel records the cancel before the transport is
\* closed, so that an interrupted send reports the context error.
BusyCancels == BusyRecordsCancel /\ st.mu = "none" /\ ~st.fin
BusyReady == BusyCancels => st.pbuf /= "held"
BusySt ==
    IF ~BusyRecordsCancel THEN st
    ELSE IF BusyCancels THEN Canceled(st)
    ELSE [st EXCEPT !.cancel = TRUE]

MgrSoftBusy ==
    /\ mg.pc = "softTry"
    /\ ~Grace
    /\ st.mu /= "none" \/ st.wlock /= "none"
    /\ BusyReady
    /\ MStep(Mgr("cancelLock"), BusySt, "closed", c2s)

\* The grace period elapsed before a cancel was written: hard cancel. A
\* cancel write still in flight fails once the transport is closed.
\* Without a grace period, only the cancel write itself is bounded.
MgrExpire ==
    /\ \/ Grace /\ mg.pc \in {"softTry", "softWait"}
       \/ CancelWriteBound /\ mg.pc = "softWait"
    /\ BusyReady
    /\ MStep(Mgr("cancelLock"), BusySt, "closed", c2s)

\* The retry goroutine's cancel write: sendPacketLocked flushes the buffer.
RgWrite ==
    /\ mg.rg = "write"
    /\ tport = "closed" \/ WEmpty
    /\ MStep([mg EXCEPT !.rg = "done"], Unlock(st), tport, c2s)

MgrSoftDone ==
    /\ mg.pc = "softWait"
    /\ mg.rg = "done"
    /\ MStep([mg EXCEPT !.rg = "none", !.pc = "cancelLock"], st, tport, c2s)

\* Hard cancel. With the fix, TryCancel: if mu is free, cancelLocked
\* terminates and reports unfinished unless already finished; if mu is held,
\* only the cancel error is recorded. Unfinished terminates the transport
\* before stream.Cancel waits for mu. Without the fix, wait for mu first.
MgrHard ==
    /\ mg.pc = "wait"
    /\ CtxNeedsCancel
    /\ ~UseSoft
    /\ IF ~TryCancelFix
       THEN MStep(Mgr("hardLock"), st, tport, c2s)
       ELSE IF st.mu = "none"
       THEN IF st.fin
            THEN MStep(Mgr("waitfin"), st, tport, c2s)
            ELSE /\ st.pbuf /= "held"
                 /\ MStep(Mgr("waitfin"), Canceled(st), "closed", c2s)
       ELSE MStep(Mgr("cancelLock"), [st EXCEPT !.cancel = TRUE],
                  IF st.fin THEN tport ELSE "closed", c2s)

\* Stream.Cancel blocking on mu, then terminating if not finished. In the
\* unfixed hard path the transport is terminated only after that.
CancelOnMu(closeTport) ==
    /\ st.mu = "none"
    /\ IF st.fin
       THEN MStep(Mgr("waitfin"), st, tport, c2s)
       ELSE /\ st.pbuf /= "held"
            /\ MStep(Mgr("waitfin"), Canceled(st),
                     IF closeTport THEN "closed" ELSE tport, c2s)

MgrCancelLock == mg.pc = "cancelLock" /\ CancelOnMu(FALSE)
MgrHardLock == mg.pc = "hardLock" /\ CancelOnMu(TRUE)

Manager == MgrTerm \/ MgrCtxFinished
           \/ MgrSoftTry \/ MgrSoftBusy \/ MgrExpire \/ RgWrite
           \/ MgrSoftDone \/ MgrHard \/ MgrCancelLock \/ MgrHardLock

-----------------------------------------------------------------------------
(* manageReader: packets for an older or terminated stream are dropped. A *)
(* message is put in pbuf and the reader blocks until it is received or   *)
(* the buffer closes. CloseSend, Error and Cancel are handled under mu,    *)
(* released in a later step.                                               *)

RStep(m, s, q) ==
    /\ mg' = m /\ st' = s /\ s2c' = q
    /\ UNCHANGED <<cl, sv, tport, c2s, aborted>>

Rdr(pc) == [mg EXCEPT !.rpc = pc]

RHead == Head(s2c)
ReaderReady == mg.rpc = "idle" /\ tport = "open" /\ s2c /= <<>>

ReaderDrop ==
    /\ ReaderReady
    /\ \/ RHead.s < cl.cur
       \/ st.term
       \/ RHead.k = "Msg" /\ st.pbuf = "closed"
    /\ RStep(mg, st, Tail(s2c))

ReaderMsg ==
    /\ ReaderReady
    /\ RHead.s = cl.cur /\ ~st.term /\ RHead.k = "Msg" /\ st.pbuf = "empty"
    /\ RStep(Rdr("putting"), [st EXCEPT !.pbuf = "set"], Tail(s2c))

ReaderPutDone ==
    /\ mg.rpc = "putting"
    /\ st.pbuf \notin {"set", "held"}
    /\ RStep(Rdr("idle"), st, s2c)

\* An error or a cancel terminates the stream; a CloseSend ends receiving,
\* and terminates the stream once both sides closed.
CtlSt(s, k) ==
    CASE k = "Error"  -> Fin(Term(s, "eof", "remote", "remote"))
      [] k = "Cancel" -> Fin(Term(s, "eof", "ctx", "rcancel"))
      [] OTHER ->
           LET r == [s EXCEPT !.recvClosed = TRUE]
           IN IF s.sendClosed THEN Fin(Term(r, "closed", "eof", "clean"))
              ELSE [r EXCEPT !.pbuf = "closed",
                             !.pbErr = IF s.pbuf = "closed" THEN @ ELSE "eof"]

ReaderCtl ==
    /\ ReaderReady
    /\ RHead.s = cl.cur /\ ~st.term
    /\ RHead.k \in {"CloseSend", "Error", "Cancel"}
    /\ st.mu = "none" /\ st.pbuf /= "held"
    /\ RStep(Rdr("holding"),
             CtlSt([st EXCEPT !.mu = "reader",
                              !.cancel = @ \/ RHead.k = "Cancel"], RHead.k),
             Tail(s2c))

ReaderRelease ==
    /\ mg.rpc = "holding"
    /\ RStep(Rdr("idle"), [st EXCEPT !.mu = "none"], s2c)

Reader == ReaderDrop \/ ReaderMsg \/ ReaderPutDone \/ ReaderCtl
          \/ ReaderRelease

=============================================================================
