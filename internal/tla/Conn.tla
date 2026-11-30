-------------------------------- MODULE Conn --------------------------------
(***************************************************************************)
(* One drpc connection: client streams on a drpcmanager.Manager, run one  *)
(* after another on one transport, against a drpcserver, with their        *)
(* writes, flushes, receives, closes and cancels, and the pool reusing the *)
(* connection.                                                             *)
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
(* Locks on the client stream: st.mu is the stream mutex, st.wlock the     *)
(* write mutex, st.rlock the read mutex, st.pbuf the packet buffer between *)
(* the reader and MsgRecv. A step is one atomic action; a lock held across two steps  *)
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
(* The model is split by process:                                          *)
(*   ConnBase    - constants, variables, shared helpers, fix toggles      *)
(*   ConnClient  - the caller, its stream's writes, reads and closes      *)
(*   ConnManager - manageStream and manageReader                          *)
(*   ConnServer  - the remote reader and handler                          *)
(*   ConnEnv     - the pool, external closes and server shutdown          *)
(***************************************************************************)
EXTENDS ConnClient, ConnManager, ConnServer, ConnEnv

\* The client side is done. The server may still be blocked: with no
\* per-stream flow control, a handler that never reads blocks the server
\* reader in Put, so it never sees a later Close or Cancel.
Terminated ==
    /\ cl.pc = "end"
    /\ cl.closer \in {"idle", "done"}
    /\ mg.pc = "idle"
    /\ IF cl.cur = 0 THEN TRUE ELSE mg.hold[cl.cur] /= "held"
    /\ wt.pc = "none"
    /\ mg.rpc = "idle"
    /\ mg.rg /= "write"

ServerIdle ==
    tport = "closed" \/ (NumFl = 0 /\ s2c = <<>> /\ sv.pc = "idle")

-----------------------------------------------------------------------------

\* Steps of the rpc processes leave the waiter and the environment alone.
P(A) == A /\ UNCHANGED <<wt, env>>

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
    /\ WF_vars(P(CloserRun)) /\ WF_vars(ExtCloseTransport /\ env.ext = "cancel")
    /\ IF Timeouts THEN WF_vars(P(CtxCancel)) ELSE TRUE
    /\ WF_vars(P(Manager) \/ MgrHold \/ MgrRelease \/ MgrFin \/ MgrSoftStart)
    /\ WF_vars(Waiter)
    /\ IF Timeouts THEN WF_vars(WaitCtxCancel) ELSE TRUE
    /\ WF_vars(P(Reader)) /\ WF_vars(P(WireFlush))
    /\ WF_vars(P(ServerReader)) /\ WF_vars(P(Handler))

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
(* properties *)

Ext == env.ext /= "none"

\* A stream the remote ended (CloseSend or error), and that finished before
\* its context was canceled, leaves the transport usable.
CleanFinishKeepsTransport == st.cleanFin => tport = "open" \/ Ext

\* A stream fails to start on this transport only because an earlier stream
\* was canceled or closed while it was still running.
NoStartOnlyAfterAbort ==
    \A s \in Streams :
        cl.res[s] = "nostart"
            => Ext \/ \E t \in Streams : t < s /\ aborted[t] /= "none"

\* A conn the pool hands out starts the next stream: the pool only reuses a
\* conn once the previous stream's context is done, so nothing about that
\* stream may close the transport after that.
TakenConnStarts ==
    \A s \in Streams : env.taken[s] => cl.res[s] /= "nostart" \/ Ext

\* The remote never receives a packet for a stream it was never invoked on.
RemoteNeverStuck == sv.rdr /= "stuck"

\* A stream that was neither canceled nor closed returns what the server
\* answered: the reply from "echo", the error from "error".
Expected(m) == CASE m = "echo" -> "ok" [] m = "error" -> "remote"
                 [] OTHER -> "never"

Returns(s) == cl.res[s] \notin {"pending", "nostart", "dialed"}

ResultsCorrect ==
    \A s \in Streams :
        Returns(s) /\ aborted[s] = "none" => cl.res[s] = Expected(sv.mode[s])

\* A stream aborted only by canceling its context returns the context error,
\* or what the server answered if that won the race, never an error from
\* the transport closing or the stream ending under it.
CanceledReportsCtx ==
    \A s \in Streams :
        Returns(s) /\ aborted[s] = "ctx"
            => cl.res[s] \in {"ctx", "marshal", Expected(sv.mode[s])}

\* Every run ends with the client side done.
EventuallyDone == <>Terminated

\* ... and, when every handler reads its stream, with the server done too.
ServerDrains == <>(Terminated /\ ServerIdle)

=============================================================================
