------------------------------ MODULE ConnBase ------------------------------
(***************************************************************************)
(* Constants, variables and the helpers shared by every process of Conn.   *)
(*                                                                         *)
(* Constants toggle known fixes so the model can be checked against bugs   *)
(* it should find:                                                         *)
(*   BusyRecordsCancel - a soft cancel that finds the stream busy records  *)
(*                   the cancel before closing the transport. FALSE        *)
(*                   violates CanceledReportsCtx: an interrupted send      *)
(*                   reports the closed transport instead.                 *)
(*   SetupReportsCancel - an invoke write on a canceled stream reports     *)
(*                   the cancel. FALSE violates CanceledReportsCtx:        *)
(*                   NewStream returns io.EOF.                             *)
(*   HoldCtx       - manageStream holds the stream context while it may    *)
(*                   still close the transport. FALSE (with UsePool)       *)
(*                   violates TakenConnStarts: a cancel racing the stream  *)
(*                   finishing closes a transport the pool already reused. *)
(*   FinishedGuard - without HoldCtx, manageStream skips canceling a       *)
(*                   finished stream (598f067). FALSE violates             *)
(*                   CleanFinishKeepsTransport and NoStartOnlyAfterAbort.  *)
(*   CheckInvoked  - soft cancel only after the invoke is written          *)
(*                   (69074e9). FALSE violates RemoteNeverStuck.           *)
(*   TryCancelFix  - hard cancel uses TryCancel and terminates the         *)
(*                   transport before waiting on mu (69074e9). FALSE       *)
(*                   deadlocks when Close holds mu waiting for a write     *)
(*                   blocked on a remote that does not read.               *)
(*   RecvAfterEOF  - Invoke receives the remote error when a send fails    *)
(*                   with io.EOF (449a8e1). FALSE violates ResultsCorrect. *)
(*   InvokedCloseFix - Close of a client stream that was never invoked     *)
(*                   sends nothing. FALSE with MarshalFail violates        *)
(*                   RemoteNeverStuck: Invoke's deferred Close after a     *)
(*                   marshal error names a stream the remote never saw.    *)
(*   CancelWriteBound - without a grace period, the soft cancel write is   *)
(*                   still bounded by a timeout. FALSE deadlocks with      *)
(*                   SoftCancel, no Grace and a "noread" handler: the      *)
(*                   cancel write to a remote that stopped reading blocks  *)
(*                   manageStream forever.                                 *)
(*   RecvFlushFix  - a receive ignores its flush failing once sending is   *)
(*                   over (8aeec05). FALSE with AutoFlush violates         *)
(*                   ResultsCorrect: Invoke returns io.EOF from flushing   *)
(*                   the rest of a request the server already rejected.    *)
(*                                                                         *)
(* Known limitation: with no per-stream flow control, a "noread" handler   *)
(* never sees a Close or Cancel sent after a message, so ServerDrains      *)
(* fails with "noread" in ServerModes.                                     *)
(***************************************************************************)
EXTENDS Naturals, Sequences

CONSTANTS
    NS,             \* number of streams run in sequence
    Msgs,           \* messages sent by a stream-mode client
    Frames,         \* frames per message
    WireCap,        \* packets in flight per direction
    ClientModes,    \* subset of {"invoke", "stream"}
    ServerModes,    \* subset of {"echo", "error", "noread"}
    Closer,         \* stream mode has a concurrent Close goroutine
    SoftCancel,
    Grace,          \* SoftCancelGrace > 0
    MarshalFail,    \* Invoke's request can fail to marshal
    FinishedGuard, CheckInvoked, TryCancelFix, RecvAfterEOF,
    InvokedCloseFix, CancelWriteBound,
    Timeouts,       \* every context is eventually canceled
    UsePool,        \* calls go through a drpcpool.Pool of capacity 1
    HoldCtx,        \* manageStream holds the stream context while canceling
    ExtClose,       \* the conn is closed, or the server shuts down, once
    Metadata,       \* calls may send invoke metadata before the invoke
    BusyRecordsCancel, \* a busy soft cancel records the cancel first
    Concurrent,     \* the next call may start while the current one runs
    SetupReportsCancel, \* invoke writes on a canceled stream report the cancel
    PoolEvict,      \* the pool may evict or expire its idle conn
    AutoFlush,      \* a data write may fill the writer's buffer and flush it
    ManualFlush,    \* stream-mode clients set ManualFlush
    RecvFlushFix    \* a receive ignores a flush error once sending is over

Streams == 1..NS
Errs == {"eof", "remote", "ctx", "tport", "closed"}

(***************************************************************************)
(* Each process keeps its state in one record, so that a step names only   *)
(* the fields it changes.                                                  *)
(*                                                                         *)
(* cl, the caller:                                                         *)
(*   pc      - program counter                                             *)
(*   nxt     - next stream to start                                        *)
(*   cur     - current stream, 0 before the first                          *)
(*   mode    - current stream's client mode                                *)
(*   err     - io.EOF from a send that is followed by a receive            *)
(*   rres    - result of the last MsgRecv                                  *)
(*   frame   - frames written of the current message                       *)
(*   msgn    - messages fully written                                      *)
(*   closer  - program counter of the goroutine calling Close              *)
(*   ctx     - current stream's context canceled                           *)
(*   res     - per stream: "pending", "nostart", "dialed", "ok", "marshal" *)
(*             or an error                                                 *)
(*                                                                         *)
(* st, the current client stream:                                          *)
(*   mu      - stream mutex: "none", "client", "closer", "reader"          *)
(*   wlock   - write mutex: "none", "client", "closer", "mgr"              *)
(*   rlock   - read mutex held by MsgRecv                                  *)
(*   pbuf    - packet buffer: "empty", "set", "held", "closed"             *)
(*   pbErr   - error pbuf was closed with                                  *)
(*   send    - s.sigs.send: error returned by later writes                 *)
(*   cancel  - s.sigs.cancel: write errors report the context error        *)
(*   invoked - Stream.Invoked                                              *)
(*   sendClosed, recvClosed - local / remote CloseSend done                *)
(*   term    - terminated                                                  *)
(*   termBy  - "none", "clean" (both closed), "remote" (error), "local"    *)
(*             (Close), "manager" (cancel), "rcancel" (remote cancel)      *)
(*   stop    - StopWrites called                                           *)
(*   fin     - finished, its context done                                  *)
(*   sfin    - the buffered manager.sfin channel, capacity 1               *)
(*   cleanFin - history: finished on a remote close or error before the    *)
(*             context was canceled                                        *)
(*                                                                         *)
(* mg, the client manager:                                                 *)
(*   pc      - manageStream program counter                                *)
(*   rg      - SendCancel retry goroutine: "none", "write", "done"         *)
(*   rpc     - manageReader program counter                                *)
(*   hold    - per stream: "none", "held" by HoldContext, "released"       *)
(*                                                                         *)
(* sv, the server's current stream and handler:                            *)
(*   cur, pc, term, pbuf, pbErr, recvClosed, sendClosed as for the client  *)
(*   rdr     - server reader: "idle", "putting", "stuck"                   *)
(*   mode    - per stream: handler mode, "none" if never invoked           *)
(*                                                                         *)
(* wt, NewClientStream for the next call, possibly from another goroutine: *)
(*   pc      - "none", "sem" (acquireSemaphore), "prev"                    *)
(*             (waitForPreviousStream), "streams" (newStream)              *)
(*   ctx     - that call's context is canceled                             *)
(*   sem     - the manager's stream semaphore is held                      *)
(*   early   - manageStream released it early, for a soft cancel           *)
(*                                                                         *)
(* env, around the rpcs:                                                   *)
(*   pooled  - the conn is in the pool                                     *)
(*   mon     - stream whose monitorStream will Put the conn, 0 if none     *)
(*   taken   - per stream: its conn was taken from the pool                *)
(*   ext     - "none", "cancel" (the server soft canceled on shutdown and  *)
(*             will close), or "done" (closed from outside the rpcs)       *)
(*                                                                         *)
(* tport is "open" or "closed". c2s and s2c are the two directions of the  *)
(* wire. aborted is, per stream, why it was aborted before it finished:    *)
(* "none", "ctx", "closer", "marshal", "ext", or "multi".                  *)
(***************************************************************************)
VARIABLES cl, st, mg, sv, wt, env, tport, c2s, s2c, aborted

vars == <<cl, st, mg, sv, wt, env, tport, c2s, s2c, aborted>>

\* A client packet written to the writer's buffer, not yet flushed.
BPkt(k, last) == [k |-> k, s |-> cl.cur, last |-> last, fl |-> FALSE]
\* A packet written straight to the wire.
Pkt(k, s, last) == [k |-> k, s |-> s, last |-> last, fl |-> TRUE]
IsFl(p) == p.fl
NumFl == Len(SelectSeq(c2s, IsFl))
\* Writer.Empty: nothing is buffered.
WEmpty == NumFl = Len(c2s)
CanS == Len(s2c) < WireCap

\* A new client stream.
NewSt ==
    [mu |-> "none", wlock |-> "none", rlock |-> FALSE, pbuf |-> "empty",
     pbErr |-> "none", send |-> "none", cancel |-> FALSE, invoked |-> FALSE,
     sendClosed |-> FALSE, recvClosed |-> FALSE, term |-> FALSE,
     termBy |-> "none", stop |-> FALSE, fin |-> FALSE, sfin |-> 0,
     cleanFin |-> FALSE]

Init ==
    /\ cl = [pc |-> "start", nxt |-> 1, cur |-> 0, mode |-> "invoke",
             err |-> "none", rres |-> "none", frame |-> 0, msgn |-> 0,
             closer |-> "done", ctx |-> FALSE,
             res |-> [s \in Streams |-> "pending"]]
    /\ st = NewSt
    /\ mg = [pc |-> "idle", rg |-> "none", rpc |-> "idle",
             hold |-> [s \in Streams |-> "none"]]
    /\ sv = [cur |-> 0, pc |-> "idle", term |-> FALSE, pbuf |-> "empty",
             pbErr |-> "none", recvClosed |-> FALSE, sendClosed |-> FALSE,
             rdr |-> "idle", mode |-> [s \in Streams |-> "none"]]
    /\ wt = [pc |-> "none", ctx |-> FALSE, sem |-> FALSE, early |-> FALSE]
    /\ env = [pooled |-> FALSE, mon |-> 0, taken |-> [s \in Streams |-> FALSE],
              ext |-> "none"]
    /\ tport = "open"
    /\ c2s = <<>> /\ s2c = <<>>
    /\ aborted = [s \in Streams |-> "none"]

TypeOK ==
    /\ cl.pc \in {"start", "newstream", "put", "marshal", "metaLock",
                  "metaWrite", "metaFlush", "invLock", "invWrite", "invFlush",
                  "msgLock", "msgFrame", "frameFlush", "msgFlushChk",
                  "msgFlush", "csMu", "csLock", "csWrite", "recvLock",
                  "recvFlush", "recvRead", "recvGet", "recvHeld", "recvDone",
                  "closeMu", "closeLock", "closeWrite", "end"}
    /\ cl.nxt \in 1..NS+1 /\ cl.cur \in 0..NS
    /\ cl.mode \in {"invoke", "stream"}
    /\ cl.err \in {"none"} \cup Errs /\ cl.rres \in {"none", "ok"} \cup Errs
    /\ cl.closer \in {"idle", "mu", "lock", "write", "done"}
    /\ cl.res \in [Streams -> {"pending", "nostart", "dialed", "ok", "marshal"}
                              \cup Errs]
    /\ st.mu \in {"none", "client", "closer", "reader"}
    /\ st.wlock \in {"none", "client", "closer", "mgr"}
    /\ st.pbuf \in {"empty", "set", "held", "closed"}
    /\ st.pbErr \in {"none"} \cup Errs
    /\ st.send \in {"none"} \cup Errs
    /\ st.termBy \in {"none", "clean", "remote", "local", "manager", "rcancel"}
    /\ st.sfin \in 0..1
    /\ mg.pc \in {"idle", "wait", "softTry", "softWait", "cancelLock",
                  "hardLock", "waitfin"}
    /\ mg.rg \in {"none", "write", "done"}
    /\ mg.rpc \in {"idle", "putting", "holding"}
    /\ sv.pc \in {"idle", "recv", "reply", "closesend", "senderr", "wait"}
    /\ sv.pbuf \in {"empty", "set", "closed"}
    /\ sv.rdr \in {"idle", "putting", "stuck"}
    /\ wt.pc \in {"none", "sem", "prev", "streams"}
    /\ env.mon \in 0..NS
    /\ tport \in {"open", "closed"}
    /\ NumFl <= WireCap /\ Len(s2c) <= WireCap
    /\ \A i \in 1..Len(c2s) - 1 : ~c2s[i].fl => ~c2s[i + 1].fl

-----------------------------------------------------------------------------
(* the client stream *)

First(old, new) == IF old = "none" THEN new ELSE old

\* Stream.terminate: signals are set once, so earlier errors win. The packet
\* buffer is closed, dropping any message not yet received. pbuf.Close waits
\* while MsgRecv holds a message it is unmarshaling, so a step that
\* terminates also needs st.pbuf /= "held".
Term(s, sendErr, recvErr, by) ==
    [s EXCEPT !.term = TRUE,
              !.termBy = IF s.term THEN @ ELSE by,
              !.send = First(@, sendErr),
              !.pbuf = "closed",
              !.pbErr = IF s.pbuf = "closed" THEN @ ELSE recvErr]

\* Stream.checkFinished: a terminated stream with no read or write in
\* progress finishes, which closes its context and sends on sfin. One step
\* suffices: the context is done before fin is set, so HoldContext never
\* succeeds on a stream already seen as finished.
Fin(s) ==
    IF s.term /\ s.wlock = "none" /\ ~s.rlock /\ ~s.fin
    THEN [s EXCEPT !.fin = TRUE, !.sfin = 1,
                   !.cleanFin = s.termBy \in {"clean", "remote"} /\ ~cl.ctx]
    ELSE s

\* Release the write mutex, then checkFinished.
Unlock(s) == Fin([s EXCEPT !.wlock = "none"])

\* rawWriteLocked's check before each frame; "none" means write.
SigErr == IF st.send /= "none" THEN st.send ELSE IF st.stop THEN "ctx" ELSE "none"

\* The invoke and its metadata report a recorded cancel instead of io.EOF:
\* the caller has no stream yet to receive the reason on.
SetupSigErr ==
    IF SetupReportsCancel /\ st.send /= "none" /\ st.cancel THEN "ctx" ELSE SigErr

\* A write that failed on the closed transport, after checkCancelError.
WriteFail == IF st.cancel THEN "ctx" ELSE "tport"

-----------------------------------------------------------------------------
(* the caller *)

Go(c, pc) == [c EXCEPT !.pc = pc]

Result(c, r) == [c EXCEPT !.res[c.cur] = r]

\* Through the pool, Invoke returns the conn to it once the call returns.
NextStream(c) == IF UsePool /\ c.mode = "invoke" THEN "put"
                 ELSE IF c.nxt > NS THEN "end" ELSE "start"

\* The call returns; Invoke first closes the stream.
Returned(c) == Go(c, IF c.mode = "invoke" THEN "closeMu" ELSE NextStream(c))

\* Without the pool, NewClientStream is called directly.
StartPc == IF UsePool THEN "newstream" ELSE "start"

\* With metadata, KindInvokeMetadata is written before the invoke.
FirstWrites == IF Metadata THEN {"metaLock", "invLock"} ELSE {"invLock"}

NumMsgs == IF cl.mode = "invoke" THEN 1 ELSE Msgs

\* Records why the current stream was aborted; "multi" for several causes.
Abort(why) == [aborted EXCEPT ![cl.cur] = IF @ \in {"none", why} THEN why
                                          ELSE "multi"]

\* A send failed with e. io.EOF means the remote ended the stream, so a
\* stream-mode caller (gRPC style) and, with the fix, Invoke receive to get
\* the real error.
SendFail(c, e) ==
    IF e = "eof" /\ (c.mode = "stream" \/ RecvAfterEOF)
    THEN [c EXCEPT !.err = e, !.pc = "recvLock"]
    ELSE Returned(Result(c, e))

\* A metadata or invoke write failed. Invoke treats it like any send error.
\* NewStream instead closes the stream and returns the error: the caller
\* never gets a stream to receive from.
SetupFail(c, e) ==
    IF c.mode = "stream" THEN Go(Result(c, e), "closeMu") ELSE SendFail(c, e)

=============================================================================
