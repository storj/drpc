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
(* Abstractions:                                                           *)
(*   - Only the transport writes made by the manager close it, so every    *)
(*     manager termination carries the context error.                      *)
(*   - The next stream starts once manageStream for the previous one has   *)
(*     returned (newStream blocks on m.streams until then) and the reader  *)
(*     has released the previous stream's mutex.                           *)
(*   - Writes go straight to the wire: no writer buffer or flush, and no   *)
(*     invoke metadata.                                                    *)
(*   - MsgRecv's pbuf Get and Done are one step, so pbuf.Close never waits *)
(*     on a message being unmarshaled; that only delays terminate.         *)
(*   - Grace expiry is a nondeterministic step, allowed any time the soft  *)
(*     cancel is still pending.                                            *)
(*   - The server stream's own locks are not modeled, and the server       *)
(*     never cancels or closes the transport.                              *)
(*   - A NewStream whose invoke write fails does not call Close.           *)
(*                                                                         *)
(* Constants toggle known fixes so the model can be checked against bugs   *)
(* it should find:                                                         *)
(*   FinishedGuard - manageStream skips canceling a finished stream        *)
(*                   (598f067). FALSE violates CleanFinishKeepsTransport   *)
(*                   and NoStartOnlyAfterAbort.                            *)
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
    InvokedCloseFix, CancelWriteBound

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
    pbuf,       \* packet buffer: "empty", "set", "closed"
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
    aborted,    \* per stream: canceled or closed before it finished, or its
                \* request failed to marshal
    smodeOf     \* per stream: server mode, "none" if never invoked

cvars == <<cpc, nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
svars == <<mu, wlock, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
           recvClosed, term, termBy, stop, cancelSig, fin, sfin, cleanFin>>
mvars == <<mpc, rg, tport, rpc>>
servars == <<scur, hpc, sterm, spbuf, spbErr, srecvClosed, ssendClosed, srdr>>
ovars == <<cres, aborted, smodeOf>>
vars == <<cvars, svars, mvars, servars, c2s, s2c, ovars>>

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
    /\ aborted = [s \in Streams |-> FALSE]
    /\ smodeOf = [s \in Streams |-> "none"]

TypeOK ==
    /\ cpc \in {"start", "marshal", "invLock", "invWrite", "msgLock", "msgFrame",
                "csMu", "csLock", "csWrite", "recvLock", "recvGet",
                "recvDone", "closeMu", "closeLock", "closeWrite", "end"}
    /\ nxt \in 1..NS+1 /\ cur \in 0..NS
    /\ cmode \in {"invoke", "stream"}
    /\ cerr \in {"none"} \cup Errs /\ rres \in {"none", "ok"} \cup Errs
    /\ clpc \in {"idle", "mu", "lock", "write", "done"}
    /\ mu \in {"none", "client", "closer", "reader"}
    /\ wlock \in {"none", "client", "closer", "mgr"}
    /\ pbuf \in {"empty", "set", "closed"} /\ pbErr \in {"none"} \cup Errs
    /\ sendSig \in {"none"} \cup Errs
    /\ termBy \in {"none", "clean", "remote", "local", "manager"}
    /\ sfin \in 0..1
    /\ mpc \in {"idle", "wait", "softTry", "softWait", "cancelLock",
                "hardLock", "waitfin"}
    /\ rg \in {"none", "write", "done"}
    /\ tport \in {"open", "closed"}
    /\ rpc \in {"idle", "putting", "holding"}
    /\ hpc \in {"idle", "recv", "reply", "closesend", "senderr", "wait"}
    /\ spbuf \in {"empty", "set", "closed"}
    /\ srdr \in {"idle", "putting", "stuck"}
    /\ Len(c2s) <= WireCap /\ Len(s2c) <= WireCap
    /\ cres \in [Streams -> {"pending", "nostart", "ok", "marshal"} \cup Errs]

-----------------------------------------------------------------------------
(* helpers *)

Pkt(k, s, last) == [k |-> k, s |-> s, last |-> last]
CanC == Len(c2s) < WireCap
CanS == Len(s2c) < WireCap
First(old, new) == IF old = "none" THEN new ELSE old

\* Stream.terminate: signals are set once, so earlier errors win. The packet
\* buffer is closed, dropping any message not yet received.
NewBy(by) == IF term THEN termBy ELSE by
Term(sendErr, recvErr, by) ==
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

\* A write that failed on the closed transport, after checkCancelError.
WriteFail == IF cancelSig THEN "ctx" ELSE "tport"

NextStream == IF nxt > NS THEN "end" ELSE "start"

Result(r) == cres' = [cres EXCEPT ![cur] = r]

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

NumMsgs == IF cmode = "invoke" THEN 1 ELSE Msgs

-----------------------------------------------------------------------------
(* client: starting a stream *)

StartFail ==
    /\ cpc = "start"
    /\ tport = "closed"
    /\ cres' = [cres EXCEPT ![nxt] = "nostart"]
    /\ nxt' = nxt + 1
    /\ cpc' = IF nxt + 1 > NS THEN "end" ELSE "start"
    /\ UNCHANGED <<cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<svars, mvars, servars, c2s, s2c, aborted, smodeOf>>

StartOK ==
    /\ cpc = "start"
    /\ tport = "open"
    /\ mpc = "idle"
    /\ rpc /= "holding"
    /\ \E m \in ClientModes :
        /\ cmode' = m
        /\ clpc' = IF Closer /\ m = "stream" THEN "idle" ELSE "done"
        /\ cpc' = IF m = "invoke" THEN "marshal" ELSE "invLock"
    /\ cur' = nxt /\ nxt' = nxt + 1
    /\ cerr' = "none" /\ rres' = "none" /\ frame' = 0 /\ msgn' = 0
    /\ ctxDone' = FALSE
    /\ mu' = "none" /\ wlock' = "none" /\ rlock' = FALSE
    /\ pbuf' = "empty" /\ pbErr' = "none" /\ sendSig' = "none"
    /\ invoked' = FALSE /\ sendClosed' = FALSE /\ recvClosed' = FALSE
    /\ term' = FALSE /\ termBy' = "none" /\ stop' = FALSE
    /\ cancelSig' = FALSE /\ fin' = FALSE /\ sfin' = 0 /\ cleanFin' = FALSE
    /\ mpc' = "wait" /\ rg' = "none"
    /\ UNCHANGED <<tport, rpc, servars, c2s, s2c, ovars>>

\* Invoke marshals the request after NewClientStream, so a marshal error
\* returns through the deferred Close of a stream that was never invoked.
Marshal ==
    /\ cpc = "marshal"
    /\ \/ cpc' = "invLock" /\ UNCHANGED <<cres, aborted>>
       \/ /\ MarshalFail
          /\ Result("marshal")
          /\ aborted' = [aborted EXCEPT ![cur] = TRUE]
          /\ cpc' = "closeMu"
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<svars, mvars, servars, c2s, s2c, smodeOf>>

-----------------------------------------------------------------------------
(* client: writes. A write takes the write mutex and checks the signals,    *)
(* then blocks on the wire; the signals are checked again between frames.   *)

InvLock ==
    /\ cpc = "invLock"
    /\ wlock = "none"
    /\ IF SigErr = "none"
       THEN /\ wlock' = "client" /\ cpc' = "invWrite"
            /\ UNCHANGED <<fin, sfin, cleanFin, cerr, cres>>
       ELSE /\ Fin(term, "none", rlock, termBy)
            /\ SendFail(SigErr)
            /\ UNCHANGED wlock
    /\ UNCHANGED <<nxt, cur, cmode, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, aborted, smodeOf>>

InvWrite ==
    /\ cpc = "invWrite"
    /\ \/ /\ tport = "open" /\ CanC
          /\ c2s' = Append(c2s, Pkt("Invoke", cur, TRUE))
          /\ invoked' = TRUE
          /\ cpc' = "msgLock"
          /\ UNCHANGED <<cerr, cres>>
       \/ /\ tport = "closed"
          /\ SendFail(WriteFail)
          /\ UNCHANGED <<c2s, invoked>>
    /\ wlock' = "none"
    /\ Fin(term, "none", rlock, termBy)
    /\ UNCHANGED <<nxt, cur, cmode, rres, frame, msgn, clpc, ctxDone>>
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

MsgFrame ==
    /\ cpc = "msgFrame"
    /\ \/ /\ tport = "open" /\ CanC
          /\ c2s' = Append(c2s, Pkt("Msg", cur, frame + 1 = Frames))
          /\ IF frame + 1 = Frames
             THEN /\ wlock' = "none"
                  /\ Fin(term, "none", rlock, termBy)
                  /\ frame' = 0 /\ msgn' = msgn + 1
                  /\ cpc' = IF msgn + 1 < NumMsgs THEN "msgLock" ELSE "csMu"
                  /\ UNCHANGED <<cerr, cres>>
             ELSE /\ frame' = frame + 1
                  /\ UNCHANGED msgn
                  /\ IF SigErr = "none"
                     THEN UNCHANGED <<wlock, cpc, fin, sfin, cleanFin, cerr,
                                      cres>>
                     ELSE /\ wlock' = "none"
                          /\ Fin(term, "none", rlock, termBy)
                          /\ SendFail(SigErr)
       \/ /\ tport = "closed"
          /\ wlock' = "none"
          /\ Fin(term, "none", rlock, termBy)
          /\ SendFail(WriteFail)
          /\ UNCHANGED <<c2s, frame, msgn>>
    /\ UNCHANGED <<nxt, cur, cmode, rres, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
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
                           pbErr>>
       ELSE /\ wlock' = "client"
            /\ sendClosed' = TRUE
            /\ IF recvClosed
               THEN Term("closed", "eof", "clean")
               ELSE /\ sendSig' = "closed"
                    /\ UNCHANGED <<term, termBy, pbuf, pbErr>>
            /\ cpc' = "csWrite"
            /\ UNCHANGED <<fin, sfin, cleanFin, cerr, cres>>
    /\ UNCHANGED <<nxt, cur, cmode, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<rlock, invoked, recvClosed, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, aborted, smodeOf>>

CsWrite ==
    /\ cpc = "csWrite"
    /\ \/ /\ tport = "open" /\ CanC
          /\ c2s' = Append(c2s, Pkt("CloseSend", cur, TRUE))
          /\ cpc' = "recvLock"
          /\ UNCHANGED <<cerr, cres>>
       \/ /\ tport = "closed"
          /\ SendFail(WriteFail)
          /\ UNCHANGED c2s
    /\ wlock' = "none"
    /\ Fin(term, "none", rlock, termBy)
    /\ UNCHANGED <<nxt, cur, cmode, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, aborted, smodeOf>>

-----------------------------------------------------------------------------
(* client: MsgRecv takes the read mutex, waits for a message or the closed *)
(* buffer, then releases the mutex and runs checkFinished.                 *)

RecvLock ==
    /\ cpc = "recvLock"
    /\ rlock' = TRUE
    /\ cpc' = "recvGet"
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, wlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig, fin, sfin,
                   cleanFin>>
    /\ UNCHANGED <<mvars, servars, c2s, s2c, ovars>>

RecvGet ==
    /\ cpc = "recvGet"
    /\ pbuf \in {"set", "closed"}
    /\ pbuf' = IF pbuf = "set" THEN "empty" ELSE "closed"
    /\ rres' = IF pbuf = "set" THEN "ok" ELSE pbErr
    /\ cpc' = "recvDone"
    /\ UNCHANGED <<nxt, cur, cmode, cerr, frame, msgn, clpc, ctxDone>>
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
            /\ UNCHANGED <<wlock>> /\ KeepTerm
       ELSE /\ Term("closed", "closed", "local")
            /\ IF CloseSkipsWrite
               THEN /\ Fin(TRUE, "none", rlock, NewBy("local"))
                    /\ UNCHANGED wlock
               ELSE /\ wlock' = who
                    /\ KeepFin

CloseWriteStep ==
    /\ \/ /\ tport = "open" /\ CanC
          /\ c2s' = Append(c2s, Pkt("Close", cur, TRUE))
       \/ /\ tport = "closed"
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
    /\ UNCHANGED <<mvars, servars, c2s, s2c, ovars>>

ClientCloseWrite ==
    /\ cpc = "closeWrite"
    /\ CloseWriteStep
    /\ cpc' = NextStream
    /\ UNCHANGED <<nxt, cur, cmode, cerr, rres, frame, msgn, clpc, ctxDone>>
    /\ UNCHANGED <<mu, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig>>
    /\ UNCHANGED <<mvars, servars, s2c, ovars>>

Client == StartOK \/ StartFail \/ Marshal \/ InvLock \/ InvWrite \/ MsgLock \/ MsgFrame
          \/ CsMu \/ CsLock \/ CsWrite \/ RecvLock \/ RecvGet \/ RecvDone
          \/ ClientCloseMu \/ ClientCloseLock \/ ClientCloseWrite

\* The caller only has the stream once NewStream wrote the invoke.
CloserStart ==
    /\ clpc = "idle"
    /\ invoked
    /\ clpc' = "mu"
    /\ aborted' = IF fin THEN aborted ELSE [aborted EXCEPT ![cur] = TRUE]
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
    /\ UNCHANGED <<mvars, servars, c2s, s2c, ovars>>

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
    /\ aborted' = IF fin THEN aborted ELSE [aborted EXCEPT ![cur] = TRUE]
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
    /\ UNCHANGED <<mu, wlock, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, stop, cancelSig, fin, cleanFin>>
    /\ UNCHANGED <<rg, tport>> /\ MgrUnchangedC

\* case <-ctx.Done(), guard: a finished stream needs no cancel.
MgrCtxFinished ==
    /\ mpc = "wait"
    /\ ctxDone
    /\ FinishedGuard /\ fin
    /\ mpc' = "waitfin"
    /\ UNCHANGED <<svars, rg, tport>> /\ MgrUnchangedC

CtxNeedsCancel == ctxDone /\ ~(FinishedGuard /\ fin)
UseSoft == SoftCancel /\ (~CheckInvoked \/ invoked)

\* Soft cancel: with a grace period, StopWrites first, then retry SendCancel.
MgrSoftStart ==
    /\ mpc = "wait"
    /\ CtxNeedsCancel
    /\ UseSoft
    /\ stop' = (stop \/ Grace)
    /\ mpc' = "softTry"
    /\ UNCHANGED <<mu, wlock, rlock, pbuf, pbErr, sendSig, invoked, sendClosed,
                   recvClosed, term, termBy, cancelSig, fin, sfin, cleanFin>>
    /\ UNCHANGED <<rg, tport>> /\ MgrUnchangedC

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
       ELSE /\ Term("eof", "ctx", "manager")
            /\ wlock' = "mgr" /\ rg' = "write" /\ mpc' = "softWait"
            /\ KeepFin
    /\ UNCHANGED <<mu, rlock, invoked, sendClosed, recvClosed, stop,
                   cancelSig>>
    /\ UNCHANGED tport /\ MgrUnchangedC

\* SendCancel reports busy and there is no grace to wait out: hard cancel.
MgrSoftBusy ==
    /\ mpc = "softTry"
    /\ ~Grace
    /\ (mu /= "none" \/ wlock /= "none")
    /\ tport' = "closed"
    /\ mpc' = "cancelLock"
    /\ UNCHANGED <<svars, rg>> /\ MgrUnchangedC

\* The grace period elapsed before a cancel was written: hard cancel. A
\* cancel write still in flight fails once the transport is closed.
\* Without a grace period, only the cancel write itself is bounded.
MgrExpire ==
    /\ \/ Grace /\ mpc \in {"softTry", "softWait"}
       \/ CancelWriteBound /\ mpc = "softWait"
    /\ tport' = "closed"
    /\ mpc' = "cancelLock"
    /\ UNCHANGED <<svars, rg>> /\ MgrUnchangedC

RgWrite ==
    /\ rg = "write"
    /\ \/ /\ tport = "open" /\ CanC
          /\ c2s' = Append(c2s, Pkt("Cancel", cur, TRUE))
       \/ /\ tport = "closed"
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

Manager == MgrTerm \/ MgrFin \/ MgrCtxFinished \/ MgrSoftStart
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
    /\ pbuf /= "set"
    /\ rpc' = "idle"
    /\ UNCHANGED <<svars, s2c>> /\ RUnchanged

ReaderCtl ==
    /\ ReaderReady
    /\ RHead.s = cur /\ ~term /\ RHead.k \in {"CloseSend", "Error"}
    /\ mu = "none"
    /\ s2c' = Tail(s2c)
    /\ mu' = "reader"
    /\ rpc' = "holding"
    /\ IF RHead.k = "Error"
       THEN /\ Term("eof", "remote", "remote")
            /\ Fin(TRUE, wlock, rlock, "remote")
            /\ UNCHANGED recvClosed
       ELSE /\ recvClosed' = TRUE
            /\ IF sendClosed
               THEN /\ Term("closed", "eof", "clean")
                    /\ Fin(TRUE, wlock, rlock, "clean")
               ELSE /\ pbuf' = "closed"
                    /\ pbErr' = IF pbuf = "closed" THEN pbErr ELSE "eof"
                    /\ UNCHANGED <<term, termBy, sendSig>> /\ KeepFin
    /\ UNCHANGED <<wlock, rlock, invoked, sendClosed, stop, cancelSig>>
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
SrvReady == srdr = "idle" /\ tport = "open" /\ c2s /= <<>>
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
    /\ SHead.k /= "Invoke"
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

ServerReader == SrvInvoke \/ SrvDrop \/ SrvStuck \/ SrvMsg \/ SrvPutDone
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
    /\ rpc = "idle"
    /\ rg /= "write"

ServerIdle ==
    tport = "closed" \/ (c2s = <<>> /\ s2c = <<>> /\ hpc = "idle")

Next ==
    \/ Client \/ CloserStart \/ CloserRun \/ CtxCancel \/ Manager \/ Reader
    \/ ServerReader \/ Handler
    \/ (Terminated /\ UNCHANGED vars)

\* Callers eventually give up on a stream (a timeout), so a remote that never
\* answers still lets every run end.
Fairness ==
    /\ WF_vars(Client) /\ WF_vars(CloserRun) /\ WF_vars(CtxCancel)
    /\ WF_vars(Manager) /\ WF_vars(Reader)
    /\ WF_vars(ServerReader) /\ WF_vars(Handler)

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
(* properties *)

\* A stream the remote ended (CloseSend or error), and that finished before
\* its context was canceled, leaves the transport usable.
CleanFinishKeepsTransport == cleanFin => tport = "open"

\* A stream fails to start on this transport only because an earlier stream
\* was canceled or closed while it was still running.
NoStartOnlyAfterAbort ==
    \A s \in Streams :
        cres[s] = "nostart" => \E t \in Streams : t < s /\ aborted[t]

\* The remote never receives a packet for a stream it was never invoked on.
RemoteNeverStuck == srdr /= "stuck"

\* A stream that was neither canceled nor closed returns what the server
\* answered: the reply from "echo", the error from "error".
Expected(m) == CASE m = "echo" -> "ok" [] m = "error" -> "remote"
                 [] OTHER -> "never"
ResultsCorrect ==
    \A s \in Streams :
        (cres[s] \notin {"pending", "nostart"} /\ ~aborted[s])
            => cres[s] = Expected(smodeOf[s])

\* Every run ends with the client side done.
EventuallyDone == <>Terminated

\* ... and, when every handler reads its stream, with the server done too.
ServerDrains == <>(Terminated /\ ServerIdle)

=============================================================================
