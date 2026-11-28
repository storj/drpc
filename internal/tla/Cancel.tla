------------------------------- MODULE Cancel -------------------------------
(***************************************************************************)
(* Cancellation of client streams on a drpcmanager.Manager, run one after  *)
(* another on one transport, against a drpcserver.                         *)
(*                                                                         *)
(* Processes and where they live in the code:                              *)
(*   client  - drpcconn.Conn.Invoke ("invoke" mode) or NewStream + Send +  *)
(*             CloseAndRecv ("stream" mode), for streams 1..NS in order    *)
(*   closer  - another goroutine calling Stream.Close in stream mode       *)
(*   ctx     - the caller canceling the current stream's context           *)
(*   manager - Manager.manageStream, with the SendCancel retry goroutine   *)
(*   reader  - Manager.manageReader -> Stream.HandlePacket                 *)
(*   server  - the remote manager's reader and an RPC handler: "echo"      *)
(*             (reads to EOF, then SendAndClose), "error" (SendError at    *)
(*             once, like an unknown rpc) or "noread" (never reads, ends   *)
(*             when its stream is terminated)                              *)
(*                                                                         *)
(* Locks on the client stream: mu is the stream mutex, wlock the write     *)
(* mutex, rlock the read mutex, pbuf the packet buffer between the reader  *)
(* and MsgRecv. A step is one atomic action; a lock held across two steps  *)
(* is what lets another process observe the in-between state. A write     *)
(* blocks while its direction of the wire holds WireCap packets.           *)
(*                                                                         *)
(* The client's drpcwire.Writer is modeled: a packet the client writes     *)
(* stays in c2s with fl FALSE, in the writer's buffer, until a flush puts   *)
(* it on the wire. Unflushed packets are always the tail of c2s, and the   *)
(* server only reads flushed ones. A flush holds the write mutex until     *)
(* the whole buffer is on the wire, one packet per step as the remote      *)
(* makes room. Packets that carry a stream's control (CloseSend, Close,    *)
(* Cancel) flush at once; data writes (metadata, invoke, message frames)   *)
(* flush only when the buffer fills, which AutoFlush allows at any write;  *)
(* MsgSend flushes unless ManualFlush; Invoke's first receive, and with    *)
(* ManualFlush every receive, flushes what is left. Writer.Reset drops     *)
(* the unflushed tail when the next stream starts.                         *)
(*                                                                         *)
(* Abstractions:                                                           *)
(*   - Besides the manager, only ExtClose and pool eviction close the      *)
(*     transport, and the server only cancels on shutdown (ExtClose).     *)
(*   - The next stream starts once manageStream for the previous one has   *)
(*     returned (newStream blocks on m.streams until then) and the reader  *)
(*     has released the previous stream's mutex.                           *)
(*   - Grace expiry is a nondeterministic step, allowed any time the soft  *)
(*     cancel is still pending.                                            *)
(*   - The server stream's own locks are not modeled, and its writes go    *)
(*     straight to the wire: every server write flushes.                   *)
(*   - The writer's sticky error is not modeled: a write to the buffer     *)
(*     after the transport closed succeeds, and a flush then fails.        *)
(*                                                                         *)
(* Constants toggle known fixes so the model can be checked against bugs   *)
(* it should find:                                                         *)
(*   BusyRecordsCancel - a soft cancel that finds the stream busy records  *)
(*                   the cancel before closing the transport. FALSE        *)
(*                   violates CanceledReportsCtx: an interrupted send      *)
(*                   reports the closed transport instead.                 *)
(*   SetupReportsCancel - an invoke write on a canceled stream reports    *)
(*                   the cancel. FALSE violates CanceledReportsCtx:        *)
(*                   NewStream returns io.EOF.                             *)
(*   HoldCtx       - manageStream holds the stream context while it may   *)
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
(*                                                                         *)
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
(*                   the rest of a request the server already rejected.   *)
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

VARIABLES
    \* client goroutines
    cpc,        \* client program counter
    nxt,        \* next stream to start
    cur,        \* current stream (0 before the first)
    cmode,      \* current stream's client mode
    cerr,       \* io.EOF from a send that is followed by a receive
    rres,       \* result of the last MsgRecv
    frame,      \* frames written of the current message
    msgn,       \* messages fully written
    clpc,       \* closer program counter
    ctxDone,    \* current stream's context canceled
    \* current client stream
    mu,         \* stream mutex: "none", "client", "closer", "reader"
    wlock,      \* write mutex: "none", "client", "closer", "mgr"
    rlock,      \* read mutex held by MsgRecv
    pbuf,       \* packet buffer: "empty", "set", "held", "closed"
    pbErr,      \* error pbuf was closed with
    sendSig,    \* s.sigs.send: error returned by later writes
    invoked,    \* Stream.Invoked
    sendClosed, \* local CloseSend done
    recvClosed, \* remote CloseSend received
    term,       \* stream terminated
    termBy,     \* "none", "clean" (both closed), "remote" (error),
                \* "local" (Close), "manager" (cancel)
    stop,       \* StopWrites called
    cancelSig,  \* s.sigs.cancel: write errors report the context error
    fin,        \* stream finished, its context done
    sfin,       \* buffered manager.sfin channel, capacity 1
    cleanFin,   \* history: finished on a remote close or error before
                \* the context was canceled
    \* client manager
    mpc,        \* manageStream program counter
    rg,         \* SendCancel retry goroutine: "none", "write", "done"
    tport,      \* "open" or "closed"
    rpc,        \* reader program counter
    \* server
    scur,       \* current server stream
    hpc,        \* handler program counter
    sterm,      \* server stream terminated
    spbuf,      \* server packet buffer
    spbErr,
    srecvClosed,
    ssendClosed,
    srdr,       \* server reader: "idle", "putting", "stuck"
    \* wire
    c2s, s2c,
    \* outcomes
    cres,       \* per stream: "pending", "nostart", "ok" or an error
    aborted,    \* per stream: why it was aborted before it finished: "none",
                \* "ctx", "closer", "marshal", "ext", or "multi"
    smodeOf,    \* per stream: server mode, "none" if never invoked
    \* pool
    pooled,     \* the conn is in the pool
    mon,        \* stream whose monitorStream will Put the conn, 0 if none
    taken,      \* per stream: its conn was taken from the pool
    holdOf,     \* per stream: "none", "held" by HoldContext, "released"
    ext,        \* "none", "cancel" (the server soft canceled on shutdown and
                \* will close), or "done" (closed from outside the rpcs)
    \* NewClientStream for the next call, possibly from another goroutine
    wpc,        \* "none", "sem" (acquireSemaphore), "prev"
                \* (waitForPreviousStream), "streams" (newStream)
    wctx,       \* that call's context is canceled
    sem,        \* the manager's stream semaphore is held
    semEarly    \* manageStream released it early, for a soft cancel

cvars == <<cpc, nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
svars == <<mu, wlock, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
           recvClosed, term, termBy, stop, cancelSig, fin, sfin, cleanFin>>
mvars == <<mpc, rg, tport, rpc>>
servars == <<scur, hpc, sterm, spbuf, spbErr, srecvClosed, ssendClosed, srdr>>
ovars == <<cres, aborted, smodeOf>>
pvars == <<pooled, mon, taken, holdOf, ext, wpc, wctx, sem, semEarly>>
vars == <<cvars, svars, mvars, servars, c2s, s2c, ovars, pvars>>

\* A client packet written to the writer's buffer, not yet flushed.
BPkt(k, last) == [k |-> k, s |-> cur, last |-> last, fl |-> FALSE]
IsFl(p) == p.fl
NumFl == Len(SelectSeq(c2s, IsFl))
\* Writer.Empty: nothing is buffered.
WEmpty == NumFl = Len(c2s)

Init ==
    /\ cpc = "start" /\ nxt = 1 /\ cur = 0 /\ cmode = "invoke"
    /\ cerr = "none" /\ rres = "none" /\ frame = 0 /\ msgn = 0
    /\ clpc = "done" /\ ctxDone = FALSE
    /\ mu = "none" /\ wlock = "none" /\ rlock = FALSE
    /\ pbuf = "empty" /\ pbErr = "none" /\ sendSig = "none"
    /\ invoked = FALSE /\ sendClosed = FALSE /\ recvClosed = FALSE
    /\ term = FALSE /\ termBy = "none" /\ stop = FALSE /\ cancelSig = FALSE
    /\ fin = FALSE /\ sfin = 0 /\ cleanFin = FALSE
    /\ mpc = "idle" /\ rg = "none" /\ tport = "open" /\ rpc = "idle"
    /\ scur = 0 /\ hpc = "idle" /\ sterm = FALSE /\ spbuf = "empty"
    /\ spbErr = "none" /\ srecvClosed = FALSE /\ ssendClosed = FALSE
    /\ srdr = "idle"
    /\ c2s = <<>> /\ s2c = <<>>
    /\ cres = [s \in Streams |-> "pending"]
    /\ aborted = [s \in Streams |-> "none"]
    /\ smodeOf = [s \in Streams |-> "none"]
    /\ pooled = FALSE /\ mon = 0 /\ taken = [s \in Streams |-> FALSE]
    /\ holdOf = [s \in Streams |-> "none"]
    /\ ext = "none"
    /\ wpc = "none" /\ wctx = FALSE /\ sem = FALSE /\ semEarly = FALSE

TypeOK ==
    /\ cpc \in {"start", "newstream", "put", "marshal", "metaLock", "metaWrite",
                "metaFlush", "invLock", "invWrite", "invFlush", "msgLock",
                "msgFrame", "frameFlush", "msgFlushChk", "msgFlush",
                "csMu", "csLock", "csWrite", "recvLock", "recvFlush",
                "recvRead", "recvGet", "recvHeld",
                "recvDone", "closeMu", "closeLock", "closeWrite", "end"}
    /\ nxt \in 1..NS+1 /\ cur \in 0..NS
    /\ cmode \in {"invoke", "stream"}
    /\ cerr \in {"none"} \cup Errs /\ rres \in {"none", "ok"} \cup Errs
    /\ clpc \in {"idle", "mu", "lock", "write", "done"}
    /\ mu \in {"none", "client", "closer", "reader"}
    /\ wlock \in {"none", "client", "closer", "mgr"}
    /\ pbuf \in {"empty", "set", "held", "closed"} /\ pbErr \in {"none"} \cup Errs
    /\ sendSig \in {"none"} \cup Errs
    /\ termBy \in {"none", "clean", "remote", "local", "manager", "rcancel"}
    /\ sfin \in 0..1
    /\ mpc \in {"idle", "wait", "softTry", "softWait", "cancelLock",
                "hardLock", "waitfin"}
    /\ rg \in {"none", "write", "done"}
    /\ tport \in {"open", "closed"}
    /\ rpc \in {"idle", "putting", "holding"}
    /\ hpc \in {"idle", "recv", "reply", "closesend", "senderr", "wait"}
    /\ spbuf \in {"empty", "set", "closed"}
    /\ srdr \in {"idle", "putting", "stuck"}
    /\ NumFl <= WireCap /\ Len(s2c) <= WireCap
    /\ \A i \in 1..Len(c2s) - 1 : ~c2s[i].fl => ~c2s[i + 1].fl
    /\ cres \in [Streams -> {"pending", "nostart", "dialed", "ok", "marshal"}
                           \cup Errs]
    /\ mon \in 0..NS
    /\ wpc \in {"none", "sem", "prev", "streams"}

-----------------------------------------------------------------------------
(* helpers *)

Pkt(k, s, last) == [k |-> k, s |-> s, last |-> last, fl |-> TRUE]
CanS == Len(s2c) < WireCap
First(old, new) == IF old = "none" THEN new ELSE old

\* Stream.terminate: signals are set once, so earlier errors win. The packet
\* buffer is closed, dropping any message not yet received.
NewBy(by) == IF term THEN termBy ELSE by
\* pbuf.Close waits while MsgRecv holds a message it is unmarshaling, so the
\* terminating step only happens once it is done.
Term(sendErr, recvErr, by) ==
    /\ pbuf /= "held"
    /\ term' = TRUE
    /\ termBy' = NewBy(by)
    /\ sendSig' = First(sendSig, sendErr)
    /\ pbuf' = "closed"
    /\ pbErr' = IF pbuf = "closed" THEN pbErr ELSE recvErr
KeepTerm == UNCHANGED <<term, termBy, sendSig, pbuf, pbErr>>

\* Stream.checkFinished, given the step's new term, write-lock holder, read
\* lock and terminator. Finishing closes the stream context and sends on sfin.
Fin(t, w, r, by) ==
    IF t /\ w = "none" /\ ~r /\ ~fin
    THEN /\ fin' = TRUE
         /\ sfin' = 1
         /\ cleanFin' = (by \in {"clean", "remote"} /\ ~ctxDone)
    ELSE UNCHANGED <<fin, sfin, cleanFin>>
KeepFin == UNCHANGED <<fin, sfin, cleanFin>>

\* rawWriteLocked's check before each frame; "none" means write.
SigErr == IF sendSig /= "none" THEN sendSig ELSE IF stop THEN "ctx" ELSE "none"

\* The invoke and its metadata report a recorded cancel instead of io.EOF:
\* the caller has no stream yet to receive the reason on.
SetupSigErr ==
    IF SetupReportsCancel /\ sendSig /= "none" /\ cancelSig THEN "ctx" ELSE SigErr

\* A write that failed on the closed transport, after checkCancelError.
WriteFail == IF cancelSig THEN "ctx" ELSE "tport"

\* Through the pool, Invoke returns the conn to it once the call returns.
NextStream == IF UsePool /\ cmode = "invoke" THEN "put"
              ELSE IF nxt > NS THEN "end" ELSE "start"

\* Without the pool, NewClientStream is called directly.
StartPc == IF UsePool THEN "newstream" ELSE "start"

\* With metadata, KindInvokeMetadata is written before the invoke.
FirstWrites == IF Metadata THEN {"metaLock", "invLock"} ELSE {"invLock"}

Result(r) == cres' = [cres EXCEPT ![cur] = r]

\* Records why the current stream was aborted; "multi" for several causes.
Abort(why) == [aborted EXCEPT ![cur] = IF @ \in {"none", why} THEN why
                                       ELSE "multi"]

\* A send failed with e. io.EOF means the remote ended the stream, so a
\* stream-mode caller (gRPC style) and, with the fix, Invoke receive to get
\* the real error. Invoke then closes the stream.
SendFail(e) ==
    IF e = "eof" /\ (cmode = "stream" \/ RecvAfterEOF)
    THEN /\ cerr' = e /\ cpc' = "recvLock"
         /\ UNCHANGED cres
    ELSE /\ Result(e)
         /\ cpc' = IF cmode = "invoke" THEN "closeMu" ELSE NextStream
         /\ UNCHANGED cerr

\* A metadata or invoke write failed. Invoke treats it like any send error.
\* NewStream instead closes the stream and returns the error: the caller
\* never gets a stream to receive from.
SetupFail(e) ==
    IF cmode = "stream"
    THEN /\ Result(e)
         /\ cpc' = "closeMu"
         /\ UNCHANGED cerr
    ELSE SendFail(e)

NumMsgs == IF cmode = "invoke" THEN 1 ELSE Msgs

-----------------------------------------------------------------------------
(* client: starting a stream *)

\* NewClientStream, run by the caller of stream nxt. Without Concurrent it
\* starts once the previous call returned; with it, from another goroutine
\* while the previous call still runs.
WaitBegin ==
    /\ wpc = "none"
    /\ nxt <= NS
    /\ IF Concurrent /\ ~UsePool THEN TRUE ELSE cpc = StartPc
    /\ wpc' = "sem" /\ wctx' = FALSE
    /\ UNCHANGED <<cvars, svars, mvars, servars, c2s, s2c, ovars, pooled, mon,
                   taken, holdOf, ext, sem, semEarly>>

WaitCtxCancel ==
    /\ wpc /= "none"
    /\ ~wctx
    /\ wctx' = TRUE
    /\ UNCHANGED <<cvars, svars, mvars, servars, c2s, s2c, ovars, pooled, mon,
                   taken, holdOf, ext, wpc, sem, semEarly>>

\* The call fails before it has a stream: "nostart" if the manager is
\* terminated, "ctx" if its context was canceled.
WaitFail(r, releaseSem) ==
    /\ cres' = [cres EXCEPT ![nxt] = r]
    /\ aborted' = IF r = "ctx" THEN [aborted EXCEPT ![nxt] = "ctx"] ELSE aborted
    /\ nxt' = nxt + 1
    /\ cpc' = IF cpc = StartPc THEN (IF nxt + 1 > NS THEN "end" ELSE "start")
              ELSE cpc
    /\ wpc' = "none"
    /\ sem' = IF releaseSem THEN FALSE ELSE sem
    \* through the pool, a failed call puts the conn it took back
    /\ pooled' = IF UsePool THEN tport = "open" ELSE pooled
    /\ mon' = IF UsePool THEN 0 ELSE mon
    /\ UNCHANGED <<cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<svars, mvars, servars, c2s, s2c, smodeOf, taken, holdOf, ext,
                   wctx, semEarly>>

\* acquireSemaphore: fails on a terminated manager or a canceled context;
\* otherwise takes the semaphore once manageStream released it.
WaitSem ==
    /\ wpc = "sem"
    /\ \/ tport = "closed" /\ WaitFail("nostart", FALSE)
       \/ tport = "open" /\ wctx /\ WaitFail("ctx", FALSE)
       \/ /\ tport = "open" /\ ~sem
          /\ sem' = TRUE /\ wpc' = "prev"
          /\ UNCHANGED <<cvars, svars, mvars, servars, c2s, s2c, ovars, pooled,
                         mon, taken, holdOf, ext, wctx, semEarly>>

\* waitForPreviousStream: the previous stream must be finished. Failing
\* releases the semaphore.
WaitPrev ==
    /\ wpc = "prev"
    /\ \/ tport = "closed" /\ WaitFail("nostart", TRUE)
       \/ wctx /\ WaitFail("ctx", TRUE)
       \/ /\ (cur = 0 \/ fin)
          /\ wpc' = "streams"
          /\ UNCHANGED <<cvars, svars, mvars, servars, c2s, s2c, ovars, pooled,
                         mon, taken, holdOf, ext, wctx, sem, semEarly>>

\* newStream: waits, ignoring the context, until manageStream for the
\* previous stream returned and released its context, then hands the stream
\* to manageStream. The caller runs it once the previous call is done.
WaitStreams ==
    /\ wpc = "streams"
    /\ \/ tport = "closed" /\ WaitFail("nostart", FALSE)
       \/ /\ tport = "open"
          /\ mpc = "idle"
          /\ (IF cur = 0 THEN TRUE ELSE holdOf[cur] /= "held")
          /\ rpc /= "holding"
          /\ cpc = StartPc
          /\ \E m \in ClientModes :
              /\ cmode' = m
              /\ clpc' = IF Closer /\ m = "stream" THEN "idle" ELSE "done"
              /\ \E w \in FirstWrites :
                    cpc' = IF m = "invoke" THEN "marshal" ELSE w
          /\ cur' = nxt /\ nxt' = nxt + 1
          /\ cerr' = "none" /\ rres' = "none" /\ frame' = 0 /\ msgn' = 0
          /\ ctxDone' = wctx
          /\ aborted' = IF wctx THEN [aborted EXCEPT ![nxt] = "ctx"] ELSE aborted
          /\ mu' = "none" /\ wlock' = "none" /\ rlock' = FALSE
          /\ pbuf' = "empty" /\ pbErr' = "none" /\ sendSig' = "none"
          /\ invoked' = FALSE /\ sendClosed' = FALSE /\ recvClosed' = FALSE
          /\ term' = FALSE /\ termBy' = "none" /\ stop' = FALSE
          /\ cancelSig' = FALSE /\ fin' = FALSE /\ sfin' = 0
          /\ cleanFin' = FALSE
          /\ mpc' = "wait" /\ rg' = "none"
          /\ wpc' = "none"
          \* Writer.Reset drops what the previous stream left buffered
          /\ c2s' = SelectSeq(c2s, IsFl)
          /\ UNCHANGED <<tport, rpc, servars, s2c, cres, smodeOf, pooled,
                         mon, taken, holdOf, ext, wctx, sem, semEarly>>

Waiter == WaitBegin \/ WaitSem \/ WaitPrev \/ WaitStreams

\* Invoke marshals the request after NewClientStream, so a marshal error
\* returns through the deferred Close of a stream that was never invoked.
Marshal ==
    /\ cpc = "marshal"
    /\ \/ (\E w \in FirstWrites : cpc' = w) /\ UNCHANGED <<cres, aborted>>
       \/ /\ MarshalFail
          /\ Result("marshal")
          /\ aborted' = Abort("marshal")
          /\ cpc' = "closeMu"
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<svars, mvars, servars, c2s, s2c, smodeOf>>

-----------------------------------------------------------------------------
(* client: writes. A write takes the write mutex and checks the signals,    *)
(* then blocks on the wire; the signals are checked again between frames.   *)

MetaLock ==
    /\ cpc = "metaLock"
    /\ wlock = "none"
    /\ IF SigErr = "none"
       THEN /\ wlock' = "client" /\ cpc' = "metaWrite"
            /\ UNCHANGED <<fin, sfin, cleanFin, cerr, cres>>
       ELSE /\ Fin(term, "none", rlock, termBy)
            /\ SetupFail(SetupSigErr)
            /\ UNCHANGED wlock
    /\ UNCHANGED <<nxt, cur, cmode, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, aborted, smodeOf>>

\* Writer.WriteFrame appends to the buffer. A write that fills it flushes,
\* holding the write mutex; with AutoFlush any write may.
KeepW == UNCHANGED <<wlock, fin, sfin, cleanFin, cerr, cres>>
WDone == wlock' = "none" /\ Fin(term, "none", rlock, termBy)

\* A flush in progress ends once every buffered packet is on the wire, or
\* fails once the transport is closed.
FlushEnds(done, fail) ==
    /\ \/ tport = "open" /\ WEmpty /\ done
       \/ tport = "closed" /\ WDone /\ fail
    /\ UNCHANGED c2s

MetaDone == cpc' = "invLock" /\ WDone /\ UNCHANGED <<cerr, cres>>

MetaWrite ==
    /\ cpc = "metaWrite"
    /\ c2s' = Append(c2s, BPkt("Meta", TRUE))
    /\ \/ MetaDone
       \/ AutoFlush /\ cpc' = "metaFlush" /\ KeepW
    /\ UNCHANGED <<frame, msgn, invoked>>
    /\ UNCHANGED <<nxt, cur, cmode, rres, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, sendClosed, recvClosed,
                   term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

MetaFlush ==
    /\ cpc = "metaFlush"
    /\ FlushEnds(MetaDone, SetupFail(WriteFail))
    /\ UNCHANGED <<frame, msgn, invoked>>
    /\ UNCHANGED <<nxt, cur, cmode, rres, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, sendClosed, recvClosed,
                   term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

InvLock ==
    /\ cpc = "invLock"
    /\ wlock = "none"
    /\ IF SigErr = "none"
       THEN /\ wlock' = "client" /\ cpc' = "invWrite"
            /\ UNCHANGED <<fin, sfin, cleanFin, cerr, cres>>
       ELSE /\ Fin(term, "none", rlock, termBy)
            /\ SetupFail(SetupSigErr)
            /\ UNCHANGED wlock
    /\ UNCHANGED <<nxt, cur, cmode, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, aborted, smodeOf>>

\* The invoke counts as written, for Stream.Invoked, once WriteFrame returned.
InvDone ==
    /\ invoked' = TRUE /\ cpc' = "msgLock" /\ WDone /\ UNCHANGED <<cerr, cres>>

InvWrite ==
    /\ cpc = "invWrite"
    /\ c2s' = Append(c2s, BPkt("Invoke", TRUE))
    /\ \/ InvDone
       \/ AutoFlush /\ cpc' = "invFlush" /\ KeepW /\ UNCHANGED invoked
    /\ UNCHANGED <<frame, msgn>>
    /\ UNCHANGED <<nxt, cur, cmode, rres, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, sendClosed, recvClosed,
                   term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

InvFlush ==
    /\ cpc = "invFlush"
    /\ FlushEnds(InvDone, SetupFail(WriteFail) /\ UNCHANGED invoked)
    /\ UNCHANGED <<frame, msgn>>
    /\ UNCHANGED <<nxt, cur, cmode, rres, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, sendClosed, recvClosed,
                   term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

MsgLock ==
    /\ cpc = "msgLock"
    /\ wlock = "none"
    /\ IF SigErr = "none"
       THEN /\ wlock' = "client" /\ frame' = 0 /\ cpc' = "msgFrame"
            /\ UNCHANGED <<fin, sfin, cleanFin, cerr, cres>>
       ELSE /\ Fin(term, "none", rlock, termBy)
            /\ SendFail(SigErr)
            /\ UNCHANGED <<wlock, frame>>
    /\ UNCHANGED <<nxt, cur, cmode, rres, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, aborted, smodeOf>>

\* After n messages: the next one, or CloseSend.
MsgDone(n) ==
    /\ cpc' = IF n < NumMsgs THEN "msgLock" ELSE "csMu"
    /\ WDone /\ UNCHANGED <<cerr, cres>>

\* A frame was written. After the last, MsgSend flushes unless ManualFlush;
\* Invoke's RawWrite does not. Between frames the signals are checked again.
FrameDone ==
    IF frame + 1 = Frames
    THEN /\ frame' = 0 /\ msgn' = msgn + 1
         /\ IF cmode = "stream" /\ ~ManualFlush
            THEN cpc' = "msgFlushChk" /\ KeepW
            ELSE MsgDone(msgn + 1)
    ELSE /\ frame' = frame + 1 /\ UNCHANGED msgn
         /\ IF SigErr = "none"
            THEN cpc' = "msgFrame" /\ KeepW
            ELSE WDone /\ SendFail(SigErr)

MsgFrame ==
    /\ cpc = "msgFrame"
    /\ c2s' = Append(c2s, BPkt("Msg", frame + 1 = Frames))
    /\ \/ FrameDone
       \/ AutoFlush /\ cpc' = "frameFlush" /\ KeepW /\ UNCHANGED <<frame, msgn>>
    /\ UNCHANGED invoked
    /\ UNCHANGED <<nxt, cur, cmode, rres, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, sendClosed, recvClosed,
                   term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

FrameFlush ==
    /\ cpc = "frameFlush"
    /\ FlushEnds(FrameDone, SendFail(WriteFail) /\ UNCHANGED <<frame, msgn>>)
    /\ UNCHANGED invoked
    /\ UNCHANGED <<nxt, cur, cmode, rres, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, sendClosed, recvClosed,
                   term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

\* rawFlushLocked: nothing to do on an empty buffer; otherwise fail on a
\* recorded cancel or the other signals, else flush.
FlushSigErr == IF cancelSig THEN "ctx" ELSE SigErr

MsgFlushChk ==
    /\ cpc = "msgFlushChk"
    /\ IF WEmpty THEN MsgDone(msgn)
       ELSE IF FlushSigErr /= "none"
       THEN WDone /\ SendFail(FlushSigErr)
       ELSE cpc' = "msgFlush" /\ KeepW
    /\ UNCHANGED <<c2s, frame, msgn, invoked>>
    /\ UNCHANGED <<nxt, cur, cmode, rres, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, sendClosed, recvClosed,
                   term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

MsgFlush ==
    /\ cpc = "msgFlush"
    /\ FlushEnds(MsgDone(msgn), SendFail(WriteFail))
    /\ UNCHANGED <<frame, msgn, invoked>>
    /\ UNCHANGED <<nxt, cur, cmode, rres, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, sendClosed, recvClosed,
                   term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

\* CloseSend: lock mu; a terminated or send-closed stream returns nil.
CsMu ==
    /\ cpc = "csMu"
    /\ mu = "none"
    /\ IF sendSig /= "none" \/ term
       THEN cpc' = "recvLock" /\ UNCHANGED mu
       ELSE mu' = "client" /\ cpc' = "csLock"
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<wlock, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig, fin, sfin,
                   cleanFin>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, ovars>>

\* ... wait for the write mutex holding mu; a stopped stream fails with the
\* context error, otherwise mark send closed (terminating if the remote
\* already closed its side) and release mu before writing.
CsLock ==
    /\ cpc = "csLock"
    /\ wlock = "none"
    /\ mu' = "none"
    /\ IF stop
       THEN /\ Fin(term, "none", rlock, termBy)
            /\ SendFail("ctx")
            /\ UNCHANGED <<wlock, sendClosed, term, termBy, sendSig, pbuf,
                           pbErr, c2s>>
       ELSE /\ wlock' = "client"
            /\ sendClosed' = TRUE
            /\ IF recvClosed
               THEN Term("closed", "eof", "clean")
               ELSE /\ sendSig' = "closed"
                    /\ UNCHANGED <<term, termBy, pbuf, pbErr>>
            /\ c2s' = Append(c2s, BPkt("CloseSend", TRUE))
            /\ cpc' = "csWrite"
            /\ UNCHANGED <<fin, sfin, cleanFin, cerr, cres>>
    /\ UNCHANGED <<nxt, cur, cmode, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<rlock, invoked, recvClosed, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

\* sendPacketLocked: the packet is buffered, then the whole buffer flushed.
CsWrite ==
    /\ cpc = "csWrite"
    /\ FlushEnds(cpc' = "recvLock" /\ WDone /\ UNCHANGED <<cerr, cres>>,
                 SendFail(WriteFail))
    /\ UNCHANGED <<nxt, cur, cmode, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

-----------------------------------------------------------------------------
(* client: MsgRecv takes the read mutex, waits for a message or the closed *)
(* buffer, then releases the mutex and runs checkFinished.                 *)

\* checkRecvFlush: Invoke's first receive, and with ManualFlush every
\* receive, flushes what is still buffered (RawFlush). With RecvFlushFix, a
\* flush error once sending is over is ignored, so the receive reports what
\* the remote sent.
RecvFlushes == cmode = "invoke" \/ ManualFlush

RecvFlushFail(e) ==
    IF RecvFlushFix /\ sendSig /= "none"
    THEN cpc' = "recvRead" /\ UNCHANGED cres
    ELSE /\ Result(e)
         /\ cpc' = IF cmode = "invoke" THEN "closeMu" ELSE NextStream

RecvLock ==
    /\ cpc = "recvLock"
    /\ IF ~RecvFlushes
       THEN cpc' = "recvRead" /\ UNCHANGED <<wlock, fin, sfin, cleanFin, cres>>
       ELSE /\ wlock = "none"
            /\ IF WEmpty
               THEN /\ cpc' = "recvRead" /\ Fin(term, "none", rlock, termBy)
                    /\ UNCHANGED <<wlock, cres>>
               ELSE IF FlushSigErr /= "none"
               THEN /\ Fin(term, "none", rlock, termBy)
                    /\ RecvFlushFail(FlushSigErr)
                    /\ UNCHANGED wlock
               ELSE /\ wlock' = "client" /\ cpc' = "recvFlush"
                    /\ UNCHANGED <<fin, sfin, cleanFin, cres>>
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, aborted, smodeOf>>

RecvFlush ==
    /\ cpc = "recvFlush"
    /\ FlushEnds(cpc' = "recvRead" /\ WDone /\ UNCHANGED cres,
                 RecvFlushFail(WriteFail))
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

RecvRead ==
    /\ cpc = "recvRead"
    /\ rlock' = TRUE
    /\ cpc' = "recvGet"
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, wlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig, fin, sfin,
                   cleanFin>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, ovars>>

\* Get marks a message held while it is unmarshaled; Done releases it.
RecvGet ==
    /\ cpc = "recvGet"
    /\ pbuf \in {"set", "closed"}
    /\ pbuf' = IF pbuf = "set" THEN "held" ELSE "closed"
    /\ rres' = IF pbuf = "set" THEN "ok" ELSE pbErr
    /\ cpc' = IF pbuf = "set" THEN "recvHeld" ELSE "recvDone"
    /\ UNCHANGED <<nxt, cur, cmode, cerr, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, wlock, rlock, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig, fin, sfin,
                   cleanFin>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, ovars>>

RecvUnmarshal ==
    /\ cpc = "recvHeld"
    /\ pbuf' = "empty"
    /\ cpc' = "recvDone"
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, wlock, rlock, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig, fin, sfin,
                   cleanFin>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, ovars>>

\* Invoke after a failed send returns the receive error, or the send error
\* if the receive succeeded.
RecvDone ==
    /\ cpc = "recvDone"
    /\ rlock' = FALSE
    /\ Fin(term, wlock, FALSE, termBy)
    /\ Result(IF cmode = "invoke" /\ cerr /= "none" /\ rres = "ok"
              THEN cerr ELSE rres)
    /\ cpc' = IF cmode = "invoke" THEN "closeMu" ELSE NextStream
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, wlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, aborted, smodeOf>>

-----------------------------------------------------------------------------
(* Stream.Close, from Invoke's defer (client) or another goroutine (closer): *)
(* lock mu, return if terminated; wait for the write mutex holding mu;      *)
(* return if stopped; else terminate, release mu, write Close.              *)

CloseMuStep(who) ==
    /\ mu = "none"
    /\ IF term THEN UNCHANGED mu ELSE mu' = who

\* With the fix, a stream never invoked is closed locally: the remote has no
\* stream for a Close to go to and would wait for one forever.
CloseSkipsWrite == stop \/ (InvokedCloseFix /\ ~invoked)

CloseLockStep(who) ==
    /\ wlock = "none"
    /\ mu' = "none"
    /\ IF stop
       THEN /\ Fin(term, "none", rlock, termBy)
            /\ UNCHANGED <<wlock, c2s>> /\ KeepTerm
       ELSE /\ Term("closed", "closed", "local")
            /\ IF CloseSkipsWrite
               THEN /\ Fin(TRUE, "none", rlock, NewBy("local"))
                    /\ UNCHANGED <<wlock, c2s>>
               ELSE /\ wlock' = who
                    /\ c2s' = Append(c2s, BPkt("Close", TRUE))
                    /\ KeepFin

\* The flush of the Close; nothing checks its error.
CloseWriteStep ==
    /\ tport = "closed" \/ WEmpty
    /\ UNCHANGED c2s
    /\ wlock' = "none"
    /\ Fin(term, "none", rlock, termBy)

ClientCloseMu ==
    /\ cpc = "closeMu"
    /\ CloseMuStep("client")
    /\ cpc' = IF term THEN NextStream ELSE "closeLock"
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<wlock, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig, fin, sfin,
                   cleanFin>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, ovars>>

ClientCloseLock ==
    /\ cpc = "closeLock"
    /\ CloseLockStep("client")
    /\ cpc' = IF CloseSkipsWrite THEN NextStream ELSE "closeWrite"
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<rlock, invoked, sendClosed, recvClosed, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, ovars>>

ClientCloseWrite ==
    /\ cpc = "closeWrite"
    /\ CloseWriteStep
    /\ cpc' = NextStream
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, ovars>>

Client == Marshal \/ MetaLock \/ MetaWrite \/ MetaFlush \/ InvLock \/ InvWrite
          \/ InvFlush \/ MsgLock \/ MsgFrame \/ FrameFlush \/ MsgFlushChk
          \/ MsgFlush \/ CsMu \/ CsLock \/ CsWrite \/ RecvLock \/ RecvFlush
          \/ RecvRead \/ RecvGet \/ RecvUnmarshal \/ RecvDone
          \/ ClientCloseMu \/ ClientCloseLock \/ ClientCloseWrite

\* The caller only has the stream once NewStream wrote the invoke.
CloserStart ==
    /\ clpc = "idle"
    /\ invoked
    /\ clpc' = "mu"
    /\ aborted' = IF fin THEN aborted ELSE Abort("closer")
    /\ UNCHANGED <<cpc, nxt, cur, cmode, cerr, rres, frame, msgn, ctxDone>>
    /\ UNCHANGED <<svars, mvars, servars, c2s, s2c, cres, smodeOf>>

CloserMu ==
    /\ clpc = "mu"
    /\ CloseMuStep("closer")
    /\ clpc' = IF term THEN "done" ELSE "lock"
    /\ UNCHANGED <<cpc, nxt, cur, cmode, cerr, rres, frame, msgn, ctxDone>>
    /\ UNCHANGED <<wlock, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig, fin, sfin,
                   cleanFin>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, ovars>>

CloserLock ==
    /\ clpc = "lock"
    /\ CloseLockStep("closer")
    /\ clpc' = IF CloseSkipsWrite THEN "done" ELSE "write"
    /\ UNCHANGED <<cpc, nxt, cur, cmode, cerr, rres, frame, msgn, ctxDone>>
    /\ UNCHANGED <<rlock, invoked, sendClosed, recvClosed, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, ovars>>

CloserWrite ==
    /\ clpc = "write"
    /\ CloseWriteStep
    /\ clpc' = "done"
    /\ UNCHANGED <<cpc, nxt, cur, cmode, cerr, rres, frame, msgn, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, ovars>>

CloserRun == CloserMu \/ CloserLock \/ CloserWrite

-----------------------------------------------------------------------------
(* caller context: may be canceled at any time, including after the stream  *)
(* finished, which is what pooled callers do.                               *)

\* A cancel before the stream finished aborts it. One after is what pooled
\* callers do once the stream context is done, and must be harmless.
CtxCancel ==
    /\ cur >= 1
    /\ ~ctxDone
    /\ ctxDone' = TRUE
    /\ aborted' = IF fin THEN aborted ELSE Abort("ctx")
    /\ UNCHANGED <<cpc, nxt, cur, cmode, cerr, rres, frame, msgn, clpc>>
    /\ UNCHANGED <<svars, mvars, servars, c2s, s2c, cres, smodeOf>>

-----------------------------------------------------------------------------
(* manager: manageStream *)

MgrUnchangedC == UNCHANGED <<cvars, c2s, s2c, servars, ovars, rpc>>

\* case <-m.sigs.term.Signal(): stream.Cancel(err), which blocks on mu.
MgrTerm ==
    /\ mpc = "wait"
    /\ tport = "closed"
    /\ mpc' = "cancelLock"
    /\ UNCHANGED <<svars, rg, tport>> /\ MgrUnchangedC

\* case <-m.sfin: the stream finished.
MgrFin ==
    /\ mpc \in {"wait", "waitfin"}
    /\ sfin = 1
    /\ sfin' = 0
    /\ mpc' = "idle"
    /\ sem' = IF semEarly THEN sem ELSE FALSE
    /\ semEarly' = FALSE
    /\ UNCHANGED <<mu, wlock, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig, fin, cleanFin>>
    /\ UNCHANGED <<rg, tport>> /\ MgrUnchangedC
    /\ UNCHANGED <<pooled, mon, taken, holdOf, ext, wpc, wctx>>

\* case <-ctx.Done(), guard: a finished stream needs no cancel.
MgrCtxFinished ==
    /\ mpc = "wait"
    /\ ctxDone
    /\ FinishedGuard /\ ~HoldCtx /\ fin
    /\ mpc' = "waitfin"
    /\ UNCHANGED <<svars, rg, tport>> /\ MgrUnchangedC

\* With HoldCtx, the cancel only proceeds once HoldContext succeeded.
CtxNeedsCancel ==
    /\ ctxDone
    /\ IF HoldCtx THEN holdOf[cur] = "held" ELSE ~(FinishedGuard /\ fin)
UseSoft == SoftCancel /\ (~CheckInvoked \/ invoked)

\* Soft cancel: with a grace period, StopWrites first, then retry SendCancel.
MgrSoftStart ==
    /\ mpc = "wait"
    /\ CtxNeedsCancel
    /\ UseSoft
    /\ stop' = (stop \/ Grace)
    /\ mpc' = "softTry"
    /\ sem' = FALSE /\ semEarly' = TRUE
    /\ UNCHANGED <<mu, wlock, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, cancelSig, fin, sfin, cleanFin>>
    /\ UNCHANGED <<rg, tport>> /\ MgrUnchangedC
    /\ UNCHANGED <<pooled, mon, taken, holdOf, ext, wpc, wctx>>

\* SendCancel when neither mutex is held: no-op if terminated, otherwise
\* terminate, release mu and keep the write mutex for the cancel write,
\* which the retry goroutine makes.
MgrSoftTry ==
    /\ mpc = "softTry"
    /\ mu = "none" /\ wlock = "none"
    /\ IF term
       THEN /\ mpc' = "cancelLock"
            /\ Fin(term, "none", rlock, termBy)
            /\ UNCHANGED <<wlock, rg>> /\ KeepTerm
            /\ UNCHANGED c2s
       ELSE /\ Term("eof", "ctx", "manager")
            /\ wlock' = "mgr" /\ rg' = "write" /\ mpc' = "softWait"
            /\ c2s' = Append(c2s, BPkt("Cancel", TRUE))
            /\ KeepFin
    /\ UNCHANGED <<mu, rlock, invoked, sendClosed, recvClosed, stop,
                   cancelSig>>
    /\ UNCHANGED <<tport, cvars, s2c, servars, ovars, rpc>>

\* SendCancel reports busy and there is no grace to wait out: hard cancel.
\* With the fix, stream.TryCancel records the cancel before the transport is
\* closed, so that an interrupted send reports the context error.
BusyCancel ==
    IF BusyRecordsCancel
    THEN IF mu = "none" /\ ~fin
         THEN /\ cancelSig' = TRUE
              /\ Term("eof", "ctx", "manager")
              /\ Fin(TRUE, wlock, rlock, NewBy("manager"))
              /\ UNCHANGED <<mu, wlock, rlock, invoked, sendClosed, recvClosed,
                             stop>>
         ELSE /\ cancelSig' = TRUE
              /\ UNCHANGED <<mu, wlock, rlock, pbuf, pbErr, sendSig, invoked,
                             sendClosed, recvClosed, term, termBy, stop, fin,
                             sfin, cleanFin>>
    ELSE UNCHANGED svars

MgrSoftBusy ==
    /\ mpc = "softTry"
    /\ ~Grace
    /\ (mu /= "none" \/ wlock /= "none")
    /\ BusyCancel
    /\ tport' = "closed"
    /\ mpc' = "cancelLock"
    /\ UNCHANGED rg /\ MgrUnchangedC

\* The grace period elapsed before a cancel was written: hard cancel. A
\* cancel write still in flight fails once the transport is closed.
\* Without a grace period, only the cancel write itself is bounded.
MgrExpire ==
    /\ \/ Grace /\ mpc \in {"softTry", "softWait"}
       \/ CancelWriteBound /\ mpc = "softWait"
    /\ BusyCancel
    /\ tport' = "closed"
    /\ mpc' = "cancelLock"
    /\ UNCHANGED rg /\ MgrUnchangedC

RgWrite ==
    /\ rg = "write"
    /\ tport = "closed" \/ WEmpty
    /\ UNCHANGED c2s
    /\ wlock' = "none"
    /\ Fin(term, "none", rlock, termBy)
    /\ rg' = "done"
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mpc, tport, rpc, cvars, s2c, servars, ovars>>

MgrSoftDone ==
    /\ mpc = "softWait"
    /\ rg = "done"
    /\ rg' = "none"
    /\ mpc' = "cancelLock"
    /\ UNCHANGED <<svars, tport>> /\ MgrUnchangedC

\* Hard cancel. With the fix, TryCancel: if mu is free, cancelLocked
\* terminates and reports unfinished unless already finished; if mu is held,
\* only the cancel error is recorded. Unfinished terminates the transport
\* before stream.Cancel waits for mu. Without the fix, wait for mu first.
MgrHard ==
    /\ mpc = "wait"
    /\ CtxNeedsCancel
    /\ ~UseSoft
    /\ IF ~TryCancelFix
       THEN /\ mpc' = "hardLock"
            /\ UNCHANGED <<svars, tport>>
       ELSE IF mu = "none"
       THEN /\ mpc' = "waitfin"
            /\ IF fin
               THEN UNCHANGED <<svars, tport>>
               ELSE /\ cancelSig' = TRUE
                    /\ Term("eof", "ctx", "manager")
                    /\ Fin(TRUE, wlock, rlock, NewBy("manager"))
                    /\ tport' = "closed"
                    /\ UNCHANGED <<mu, wlock, rlock, invoked, sendClosed,
                                   recvClosed, stop>>
       ELSE /\ mpc' = "cancelLock"
            /\ cancelSig' = TRUE
            /\ tport' = IF fin THEN tport ELSE "closed"
            /\ UNCHANGED <<mu, wlock, rlock, pbuf, pbErr, sendSig, invoked,
                           sendClosed, recvClosed, term, termBy, stop, fin,
                           sfin, cleanFin>>
    /\ UNCHANGED rg /\ MgrUnchangedC

\* Stream.Cancel blocking on mu, then terminating if not finished. In the
\* unfixed hard path the transport is terminated only after that.
CancelOnMu(closeTport) ==
    /\ mu = "none"
    /\ mpc' = "waitfin"
    /\ IF fin
       THEN UNCHANGED <<svars, tport>>
       ELSE /\ cancelSig' = TRUE
            /\ Term("eof", "ctx", "manager")
            /\ Fin(TRUE, wlock, rlock, NewBy("manager"))
            /\ tport' = IF closeTport THEN "closed" ELSE tport
            /\ UNCHANGED <<mu, wlock, rlock, invoked, sendClosed, recvClosed,
                           stop>>
    /\ UNCHANGED rg /\ MgrUnchangedC

MgrCancelLock == mpc = "cancelLock" /\ CancelOnMu(FALSE)
MgrHardLock == mpc = "hardLock" /\ CancelOnMu(TRUE)

Manager == MgrTerm \/ MgrCtxFinished
           \/ MgrSoftTry \/ MgrSoftBusy \/ MgrExpire \/ RgWrite
           \/ MgrSoftDone \/ MgrHard \/ MgrCancelLock \/ MgrHardLock

-----------------------------------------------------------------------------
(* reader: packets for an older or terminated stream are dropped. A message *)
(* is put in pbuf and the reader blocks until it is received or the buffer  *)
(* closes. CloseSend and Error are handled under mu, released later.        *)

RHead == Head(s2c)
ReaderReady == rpc = "idle" /\ tport = "open" /\ s2c /= <<>>
RUnchanged == UNCHANGED <<cvars, mpc, rg, tport, servars, c2s, ovars>>

ReaderDrop ==
    /\ ReaderReady
    /\ \/ RHead.s < cur
       \/ term
       \/ RHead.k = "Msg" /\ pbuf = "closed"
    /\ s2c' = Tail(s2c)
    /\ UNCHANGED <<svars, rpc>> /\ RUnchanged

ReaderMsg ==
    /\ ReaderReady
    /\ RHead.s = cur /\ ~term /\ RHead.k = "Msg" /\ pbuf = "empty"
    /\ s2c' = Tail(s2c)
    /\ pbuf' = "set"
    /\ rpc' = "putting"
    /\ UNCHANGED <<mu, wlock, rlock, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig, fin, sfin,
                   cleanFin>>
    /\ RUnchanged

ReaderPutDone ==
    /\ rpc = "putting"
    /\ pbuf \notin {"set", "held"}
    /\ rpc' = "idle"
    /\ UNCHANGED <<svars, s2c>> /\ RUnchanged

ReaderCtl ==
    /\ ReaderReady
    /\ RHead.s = cur /\ ~term /\ RHead.k \in {"CloseSend", "Error", "Cancel"}
    /\ mu = "none"
    /\ s2c' = Tail(s2c)
    /\ mu' = "reader"
    /\ rpc' = "holding"
    /\ cancelSig' = (cancelSig \/ RHead.k = "Cancel")
    /\ IF RHead.k = "Error"
       THEN /\ Term("eof", "remote", "remote")
            /\ Fin(TRUE, wlock, rlock, "remote")
            /\ UNCHANGED recvClosed
       ELSE IF RHead.k = "Cancel"
       THEN /\ Term("eof", "ctx", "rcancel")
            /\ Fin(TRUE, wlock, rlock, "rcancel")
            /\ UNCHANGED recvClosed
       ELSE /\ recvClosed' = TRUE
            /\ IF sendClosed
               THEN /\ Term("closed", "eof", "clean")
                    /\ Fin(TRUE, wlock, rlock, "clean")
               ELSE /\ pbuf /= "held"
                    /\ pbuf' = "closed"
                    /\ pbErr' = IF pbuf = "closed" THEN pbErr ELSE "eof"
                    /\ UNCHANGED <<term, termBy, sendSig>> /\ KeepFin
    /\ UNCHANGED <<wlock, rlock, invoked, sendClosed, stop>>
    /\ RUnchanged

ReaderRelease ==
    /\ rpc = "holding"
    /\ mu' = "none"
    /\ rpc' = "idle"
    /\ UNCHANGED <<wlock, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig, fin, sfin,
                   cleanFin>>
    /\ UNCHANGED s2c /\ RUnchanged

Reader == ReaderDrop \/ ReaderMsg \/ ReaderPutDone \/ ReaderCtl
          \/ ReaderRelease

-----------------------------------------------------------------------------
(* server reader: an invoke waits until the handler loop is ready for the   *)
(* next stream. Packets for older or terminated streams, and frames before  *)
(* a message's last, are dropped. A packet for a stream never invoked makes *)
(* it wait forever for that stream, so it stops reading.                    *)

SHead == Head(c2s)
SrvReady == srdr = "idle" /\ tport = "open" /\ NumFl > 0
SUnchanged == UNCHANGED <<cvars, svars, mvars, cres, aborted>>

SrvInvoke ==
    /\ SrvReady
    /\ SHead.k = "Invoke"
    /\ hpc = "idle"
    /\ \E m \in ServerModes :
        /\ smodeOf' = [smodeOf EXCEPT ![SHead.s] = m]
        /\ hpc' = CASE m = "echo"   -> "recv"
                    [] m = "error"  -> "senderr"
                    [] m = "noread" -> "wait"
    /\ scur' = SHead.s
    /\ sterm' = FALSE /\ spbuf' = "empty" /\ spbErr' = "none"
    /\ srecvClosed' = FALSE /\ ssendClosed' = FALSE
    /\ c2s' = Tail(c2s)
    /\ UNCHANGED srdr /\ UNCHANGED s2c /\ SUnchanged

\* Metadata is forwarded like an invoke, once the handler loop is ready, and
\* kept until an invoke for the same stream arrives.
SrvMeta ==
    /\ SrvReady
    /\ SHead.k = "Meta"
    /\ SHead.s > scur
    /\ hpc = "idle"
    /\ c2s' = Tail(c2s)
    /\ UNCHANGED <<scur, hpc, sterm, spbuf, spbErr, srecvClosed, ssendClosed,
                   srdr, smodeOf, s2c>>
    /\ SUnchanged

SrvDrop ==
    /\ SrvReady
    /\ SHead.k /= "Invoke"
    /\ \/ SHead.s < scur
       \/ SHead.s = scur /\ sterm
       \/ SHead.s = scur /\ SHead.k = "Msg" /\ (~SHead.last \/ spbuf = "closed")
    /\ c2s' = Tail(c2s)
    /\ UNCHANGED <<servars, smodeOf>> /\ UNCHANGED s2c /\ SUnchanged

SrvStuck ==
    /\ SrvReady
    /\ SHead.k \notin {"Invoke", "Meta"}
    /\ SHead.s > scur
    /\ srdr' = "stuck"
    /\ UNCHANGED <<scur, hpc, sterm, spbuf, spbErr, srecvClosed, ssendClosed,
                   c2s, smodeOf>>
    /\ UNCHANGED s2c /\ SUnchanged

SrvMsg ==
    /\ SrvReady
    /\ SHead.s = scur /\ ~sterm /\ SHead.k = "Msg" /\ SHead.last
    /\ spbuf = "empty"
    /\ spbuf' = "set"
    /\ srdr' = "putting"
    /\ c2s' = Tail(c2s)
    /\ UNCHANGED <<scur, hpc, sterm, spbErr, srecvClosed, ssendClosed,
                   smodeOf>>
    /\ UNCHANGED s2c /\ SUnchanged

SrvPutDone ==
    /\ srdr = "putting"
    /\ spbuf /= "set"
    /\ srdr' = "idle"
    /\ UNCHANGED <<scur, hpc, sterm, spbuf, spbErr, srecvClosed, ssendClosed,
                   c2s, smodeOf>>
    /\ UNCHANGED s2c /\ SUnchanged

SrvCtl ==
    /\ SrvReady
    /\ SHead.s = scur /\ ~sterm /\ SHead.k \in {"CloseSend", "Cancel", "Close"}
    /\ c2s' = Tail(c2s)
    /\ spbuf' = "closed"
    /\ spbErr' = IF spbuf = "closed" THEN spbErr
                 ELSE CASE SHead.k = "CloseSend" -> "eof"
                        [] SHead.k = "Cancel"    -> "ctx"
                        [] SHead.k = "Close"     -> "closed"
    /\ srecvClosed' = (srecvClosed \/ SHead.k = "CloseSend")
    /\ sterm' = (SHead.k /= "CloseSend" \/ ssendClosed)
    /\ UNCHANGED <<scur, hpc, ssendClosed, srdr, smodeOf>>
    /\ UNCHANGED s2c /\ SUnchanged

ServerReader == SrvInvoke \/ SrvMeta \/ SrvDrop \/ SrvStuck \/ SrvMsg \/ SrvPutDone
                \/ SrvCtl

(* handler *)

HUnchanged == UNCHANGED <<scur, srdr, c2s, smodeOf>> /\ SUnchanged

HRecv ==
    /\ hpc = "recv"
    /\ spbuf \in {"set", "closed"}
    /\ IF spbuf = "set"
       THEN spbuf' = "empty" /\ UNCHANGED hpc
       ELSE /\ hpc' = IF spbErr = "eof" THEN "reply" ELSE "senderr"
            /\ UNCHANGED spbuf
    /\ UNCHANGED <<sterm, spbErr, srecvClosed, ssendClosed, s2c>>
    /\ HUnchanged

\* SendAndClose: MsgSend, then CloseSend. A terminated stream fails the send
\* and the handler returns an error, which SendError then ignores.
HReply ==
    /\ hpc = "reply"
    /\ tport = "open"
    /\ IF sterm
       THEN hpc' = "senderr" /\ UNCHANGED s2c
       ELSE /\ CanS
            /\ s2c' = Append(s2c, Pkt("Msg", scur, TRUE))
            /\ hpc' = "closesend"
    /\ UNCHANGED <<sterm, spbuf, spbErr, srecvClosed, ssendClosed>>
    /\ HUnchanged

HCloseSend ==
    /\ hpc = "closesend"
    /\ tport = "open"
    /\ IF sterm
       THEN UNCHANGED <<s2c, ssendClosed, sterm>>
       ELSE /\ CanS
            /\ s2c' = Append(s2c, Pkt("CloseSend", scur, TRUE))
            /\ ssendClosed' = TRUE
            /\ sterm' = srecvClosed
    /\ hpc' = "idle"
    /\ UNCHANGED <<spbuf, spbErr, srecvClosed>>
    /\ HUnchanged

HSendErr ==
    /\ hpc = "senderr"
    /\ tport = "open"
    /\ IF sterm
       THEN UNCHANGED <<s2c, sterm, spbuf, spbErr>>
       ELSE /\ CanS
            /\ s2c' = Append(s2c, Pkt("Error", scur, TRUE))
            /\ sterm' = TRUE
            /\ spbuf' = "closed"
            /\ spbErr' = First(spbErr, "closed")
    /\ hpc' = "idle"
    /\ UNCHANGED <<srecvClosed, ssendClosed>>
    /\ HUnchanged

HWait ==
    /\ hpc = "wait"
    /\ sterm
    /\ hpc' = "senderr"
    /\ UNCHANGED <<sterm, spbuf, spbErr, srecvClosed, ssendClosed, s2c>>
    /\ HUnchanged

Handler == HRecv \/ HReply \/ HCloseSend \/ HSendErr \/ HWait

-----------------------------------------------------------------------------

\* The client side is done. The server may still be blocked: with no
\* per-stream flow control, a handler that never reads blocks the server
\* reader in Put, so it never sees a later Close or Cancel.
Terminated ==
    /\ cpc = "end"
    /\ clpc \in {"idle", "done"}
    /\ mpc = "idle"
    /\ (IF cur = 0 THEN TRUE ELSE holdOf[cur] /= "held")
    /\ wpc = "none"
    /\ rpc = "idle"
    /\ rg /= "write"

ServerIdle ==
    tport = "closed" \/ (NumFl = 0 /\ s2c = <<>> /\ hpc = "idle")

-----------------------------------------------------------------------------
(* pool: Take hands out the pooled conn only once Unblocked, the previous   *)
(* stream's context, is done, and otherwise dials a new one, which ends     *)
(* this model's use of the transport. Invoke Puts the conn back when it     *)
(* returns; a stream's monitorStream Puts it once the stream's context is   *)
(* done. Put drops a closed conn.                                           *)

\* The stream context is done when the stream finishes, unless HoldContext
\* got there first; then when manageStream returns.
StreamCtxDone ==
    \/ fin /\ holdOf[cur] = "none"
    \/ holdOf[cur] = "released"

\* case <-ctx.Done() with HoldCtx: HoldContext fails if the context is
\* already done, so the stream finished and needs no cancel.
MgrHold ==
    /\ HoldCtx
    /\ mpc = "wait"
    /\ ctxDone
    /\ holdOf[cur] = "none"
    /\ IF fin
       THEN mpc' = "waitfin" /\ UNCHANGED holdOf
       ELSE holdOf' = [holdOf EXCEPT ![cur] = "held"] /\ UNCHANGED mpc
    /\ UNCHANGED <<cvars, svars, rg, tport, rpc, servars, c2s, s2c, ovars,
                   pooled, mon, taken, ext, wpc, wctx, sem, semEarly>>

\* ReleaseContext as manageStream returns, before the next stream starts.
MgrRelease ==
    /\ mpc = "idle"
    /\ cur >= 1 /\ holdOf[cur] = "held"
    /\ holdOf' = [holdOf EXCEPT ![cur] = "released"]
    /\ UNCHANGED <<cvars, svars, mvars, servars, c2s, s2c, ovars, pooled, mon,
                   taken, ext, wpc, wctx, sem, semEarly>>

PoolTake ==
    /\ UsePool
    /\ cpc = "start"
    /\ IF pooled /\ tport = "open" /\ (IF cur = 0 THEN TRUE ELSE StreamCtxDone)
       THEN /\ cpc' = "newstream" /\ mon' = nxt
            /\ pooled' = FALSE
            /\ taken' = [taken EXCEPT ![nxt] = TRUE]
            /\ UNCHANGED <<cres, nxt>>
       ELSE IF nxt = 1
       THEN /\ cpc' = "newstream" /\ mon' = nxt
            /\ UNCHANGED <<pooled, taken, cres, nxt>>
       ELSE /\ cres' = [s \in Streams |-> IF s >= nxt THEN "dialed" ELSE cres[s]]
            /\ nxt' = NS + 1
            /\ cpc' = "end"
            /\ UNCHANGED <<pooled, mon, taken>>
    /\ UNCHANGED <<cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<svars, mvars, servars, c2s, s2c, aborted, smodeOf, holdOf, ext, wpc, wctx, sem, semEarly>>

PoolPut ==
    /\ cpc = "put"
    /\ pooled' = (tport = "open")
    /\ mon' = 0
    /\ cpc' = IF nxt > NS THEN "end" ELSE "start"
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<svars, mvars, servars, c2s, s2c, ovars, taken, holdOf, ext, wpc, wctx, sem, semEarly>>

MonPut ==
    /\ mon = cur /\ cur >= 1
    /\ cmode = "stream"
    /\ StreamCtxDone
    /\ pooled' = (tport = "open")
    /\ mon' = 0
    /\ UNCHANGED <<cvars, svars, mvars, servars, c2s, s2c, ovars, taken, holdOf, ext, wpc, wctx, sem, semEarly>>

\* The server shuts down with SoftCancel: the handler's context is canceled,
\* so the server manager soft cancels the running stream, and ServeOne then
\* returns and closes the transport.
SrvShutdownCancel ==
    /\ ExtClose
    /\ ext = "none"
    /\ tport = "open"
    /\ scur >= 1 /\ ~sterm /\ hpc /= "idle"
    /\ CanS
    /\ s2c' = Append(s2c, Pkt("Cancel", scur, TRUE))
    /\ sterm' = TRUE
    /\ spbuf' = "closed"
    /\ spbErr' = First(spbErr, "ctx")
    /\ ext' = "cancel"
    /\ aborted' = IF cur >= 1 /\ ~fin THEN Abort("ext") ELSE aborted
    /\ UNCHANGED <<cvars, svars, mvars, scur, hpc, srecvClosed, ssendClosed,
                   srdr, c2s, cres, smodeOf, pooled, mon, taken, holdOf, wpc, wctx, sem, semEarly>>

\* Another goroutine calls conn.Close, or the server shuts down or hits its
\* InactivityTimeout: either way the transport closes under the client. A
\* stream that had not finished is aborted.
ExtCloseTransport ==
    /\ ExtClose
    /\ ext \in {"none", "cancel"}
    /\ tport = "open"
    /\ tport' = "closed"
    /\ ext' = "done"
    /\ aborted' = IF cur >= 1 /\ ~fin THEN Abort("ext") ELSE aborted
    /\ UNCHANGED <<cvars, svars, mpc, rg, rpc, servars, c2s, s2c, cres, smodeOf,
                   pooled, mon, taken, holdOf, wpc, wctx, sem, semEarly>>

\* The pool evicts its idle conn for capacity, or its expiration fires, and
\* closes it.
PoolEvictConn ==
    /\ UsePool /\ PoolEvict
    /\ pooled
    /\ pooled' = FALSE
    /\ tport' = "closed"
    /\ ext' = "done"
    /\ UNCHANGED <<cvars, svars, mpc, rg, rpc, servars, c2s, s2c, ovars, mon,
                   taken, holdOf, wpc, wctx, sem, semEarly>>

-----------------------------------------------------------------------------

\* The transport write of a flush in progress puts buffered packets on the
\* wire one at a time, as the remote makes room.
Flushing ==
    \/ cpc \in {"metaFlush", "invFlush", "frameFlush", "msgFlush", "recvFlush",
               "csWrite", "closeWrite"}
    \/ clpc = "write" \/ rg = "write"

WireFlush ==
    /\ Flushing /\ tport = "open" /\ ~WEmpty /\ NumFl < WireCap
    /\ c2s' = [c2s EXCEPT ![NumFl + 1].fl = TRUE]
    /\ UNCHANGED <<cvars, svars, mvars, servars, s2c, ovars>>

P(A) == A /\ UNCHANGED pvars

Next ==
    \/ P(Client) \/ PoolTake \/ PoolPut \/ MonPut \/ MgrHold \/ MgrRelease
    \/ ExtCloseTransport \/ SrvShutdownCancel \/ PoolEvictConn
    \/ Waiter \/ WaitCtxCancel \/ MgrFin \/ MgrSoftStart
    \/ P(CloserStart) \/ P(CloserRun) \/ P(CtxCancel) \/ P(Manager)
    \/ P(Reader) \/ P(ServerReader) \/ P(Handler) \/ P(WireFlush)
    \/ (Terminated /\ UNCHANGED vars)

\* With Timeouts, callers eventually give up on a stream, so a remote that
\* never answers still lets every run end. Without, runs must end on their
\* own, which only holds for handlers that answer.
Fairness ==
    /\ WF_vars(P(Client) \/ PoolTake \/ PoolPut) /\ WF_vars(MonPut)
    /\ WF_vars(P(CloserRun)) /\ WF_vars(ExtCloseTransport /\ ext = "cancel")
    /\ IF Timeouts THEN WF_vars(P(CtxCancel)) ELSE TRUE
    /\ WF_vars(P(Manager) \/ MgrHold \/ MgrRelease \/ MgrFin \/ MgrSoftStart)
    /\ WF_vars(Waiter)
    /\ IF Timeouts THEN WF_vars(WaitCtxCancel) ELSE TRUE
    /\ WF_vars(P(Reader)) /\ WF_vars(P(WireFlush))
    /\ WF_vars(P(ServerReader)) /\ WF_vars(P(Handler))

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
(* properties *)

\* A stream the remote ended (CloseSend or error), and that finished before
\* its context was canceled, leaves the transport usable.
CleanFinishKeepsTransport == cleanFin => tport = "open" \/ ext /= "none"

\* A stream fails to start on this transport only because an earlier stream
\* was canceled or closed while it was still running.
NoStartOnlyAfterAbort ==
    \A s \in Streams :
        cres[s] = "nostart" => ext /= "none" \/ \E t \in Streams : t < s /\ aborted[t] /= "none"

\* A conn the pool hands out starts the next stream: the pool only reuses a
\* conn once the previous stream's context is done, so nothing about that
\* stream may close the transport after that.
TakenConnStarts ==
    \A s \in Streams : taken[s] => cres[s] /= "nostart" \/ ext /= "none"

\* The remote never receives a packet for a stream it was never invoked on.
RemoteNeverStuck == srdr /= "stuck"

\* A stream that was neither canceled nor closed returns what the server
\* answered: the reply from "echo", the error from "error".
Expected(m) == CASE m = "echo" -> "ok" [] m = "error" -> "remote"
                 [] OTHER -> "never"
ResultsCorrect ==
    \A s \in Streams :
        (cres[s] \notin {"pending", "nostart", "dialed"} /\ aborted[s] = "none")
            => cres[s] = Expected(smodeOf[s])

\* A stream aborted only by canceling its context returns the context error,
\* or what the server answered if that won the race, never an error from
\* the transport closing or the stream ending under it.
CanceledReportsCtx ==
    \A s \in Streams :
        (cres[s] \notin {"pending", "nostart", "dialed"} /\ aborted[s] = "ctx")
            => cres[s] \in {"ctx", "marshal", Expected(smodeOf[s])}

\* Every run ends with the client side done.
EventuallyDone == <>Terminated

\* ... and, when every handler reads its stream, with the server done too.
ServerDrains == <>(Terminated /\ ServerIdle)

=============================================================================
