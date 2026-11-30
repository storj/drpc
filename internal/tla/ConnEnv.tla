------------------------------ MODULE ConnEnv -------------------------------
(***************************************************************************)
(* Around the rpcs: the drpcpool.Pool, closes from outside, and the server *)
(* shutting down.                                                          *)
(***************************************************************************)
EXTENDS ConnBase

-----------------------------------------------------------------------------
(* pool: Take hands out the pooled conn only once Unblocked, the previous *)
(* stream's context, is done, and otherwise dials a new one, which ends   *)
(* this model's use of the transport. Invoke Puts the conn back when it   *)
(* returns; a stream's monitorStream Puts it once the stream's context is *)
(* done. Put drops a closed conn.                                         *)

\* The stream context is done when the stream finishes, unless HoldContext
\* got there first; then when manageStream returns.
StreamCtxDone ==
    \/ st.fin /\ mg.hold[cl.cur] = "none"
    \/ mg.hold[cl.cur] = "released"

Put == [env EXCEPT !.pooled = (tport = "open"), !.mon = 0]

PoolTake ==
    /\ UsePool
    /\ cl.pc = "start"
    /\ IF env.pooled /\ tport = "open"
          /\ (IF cl.cur = 0 THEN TRUE ELSE StreamCtxDone)
       THEN /\ cl' = Go(cl, "newstream")
            /\ env' = [env EXCEPT !.mon = cl.nxt, !.pooled = FALSE,
                                  !.taken[cl.nxt] = TRUE]
       ELSE IF cl.nxt = 1
       THEN /\ cl' = Go(cl, "newstream")
            /\ env' = [env EXCEPT !.mon = cl.nxt]
       ELSE \* a new dial: the remaining calls leave this transport
            /\ cl' = [cl EXCEPT !.res = [s \in Streams |->
                                           IF s >= cl.nxt THEN "dialed" ELSE @[s]],
                                !.nxt = NS + 1, !.pc = "end"]
            /\ UNCHANGED env
    /\ UNCHANGED <<st, mg, sv, wt, tport, c2s, s2c, aborted>>

PoolPut ==
    /\ cl.pc = "put"
    /\ env' = Put
    /\ cl' = Go(cl, IF cl.nxt > NS THEN "end" ELSE "start")
    /\ UNCHANGED <<st, mg, sv, wt, tport, c2s, s2c, aborted>>

MonPut ==
    /\ env.mon = cl.cur /\ cl.cur >= 1
    /\ cl.mode = "stream"
    /\ StreamCtxDone
    /\ env' = Put
    /\ UNCHANGED <<cl, st, mg, sv, wt, tport, c2s, s2c, aborted>>

\* The pool evicts its idle conn for capacity, or its expiration fires, and
\* closes it.
PoolEvictConn ==
    /\ UsePool /\ PoolEvict
    /\ env.pooled
    /\ env' = [env EXCEPT !.pooled = FALSE, !.ext = "done"]
    /\ tport' = "closed"
    /\ UNCHANGED <<cl, st, mg, sv, wt, c2s, s2c, aborted>>

-----------------------------------------------------------------------------
(* closes from outside *)

\* A stream that had not finished when it was cut off is aborted.
AbortExt == IF cl.cur >= 1 /\ ~st.fin THEN Abort("ext") ELSE aborted

\* The server shuts down with SoftCancel: the handler's context is canceled,
\* so the server manager soft cancels the running stream, and ServeOne then
\* returns and closes the transport.
SrvShutdownCancel ==
    /\ ExtClose
    /\ env.ext = "none"
    /\ tport = "open"
    /\ sv.cur >= 1 /\ ~sv.term /\ sv.pc /= "idle"
    /\ CanS
    /\ s2c' = Append(s2c, Pkt("Cancel", sv.cur, TRUE))
    /\ sv' = [sv EXCEPT !.term = TRUE, !.pbuf = "closed",
                        !.pbErr = First(@, "ctx")]
    /\ env' = [env EXCEPT !.ext = "cancel"]
    /\ aborted' = AbortExt
    /\ UNCHANGED <<cl, st, mg, wt, tport, c2s>>

\* Another goroutine calls conn.Close, or the server shuts down or hits its
\* InactivityTimeout: either way the transport closes under the client.
ExtCloseTransport ==
    /\ ExtClose
    /\ env.ext \in {"none", "cancel"}
    /\ tport = "open"
    /\ tport' = "closed"
    /\ env' = [env EXCEPT !.ext = "done"]
    /\ aborted' = AbortExt
    /\ UNCHANGED <<cl, st, mg, sv, wt, c2s, s2c>>

=============================================================================
