----------------------------- MODULE ConnServer -----------------------------
(***************************************************************************)
(* The remote: the server manager's reader and the rpc handler. Server     *)
(* writes go straight to the wire.                                         *)
(***************************************************************************)
EXTENDS ConnBase

SStep(v, w, q) ==
    /\ sv' = v /\ c2s' = w /\ s2c' = q
    /\ UNCHANGED <<cl, st, mg, tport, aborted>>

Srv(pc) == [sv EXCEPT !.pc = pc]

-----------------------------------------------------------------------------
(* server reader: an invoke waits until the handler loop is ready for the *)
(* next stream. Packets for older or terminated streams, and frames before *)
(* a message's last, are dropped. A packet for a stream never invoked     *)
(* makes it wait forever for that stream, so it stops reading.            *)

SHead == Head(c2s)
SrvReady == sv.rdr = "idle" /\ tport = "open" /\ NumFl > 0

HandlerPc(m) == CASE m = "echo"   -> "recv"
                  [] m = "error"  -> "senderr"
                  [] m = "noread" -> "wait"

SrvInvoke ==
    /\ SrvReady
    /\ SHead.k = "Invoke"
    /\ sv.pc = "idle"
    /\ \E m \in ServerModes :
         SStep([sv EXCEPT !.mode[SHead.s] = m, !.pc = HandlerPc(m),
                          !.cur = SHead.s, !.term = FALSE, !.pbuf = "empty",
                          !.pbErr = "none", !.recvClosed = FALSE,
                          !.sendClosed = FALSE],
               Tail(c2s), s2c)

\* Metadata is forwarded like an invoke, once the handler loop is ready, and
\* kept until an invoke for the same stream arrives.
SrvMeta ==
    /\ SrvReady
    /\ SHead.k = "Meta"
    /\ SHead.s > sv.cur
    /\ sv.pc = "idle"
    /\ SStep(sv, Tail(c2s), s2c)

SrvDrop ==
    /\ SrvReady
    /\ SHead.k /= "Invoke"
    /\ \/ SHead.s < sv.cur
       \/ SHead.s = sv.cur /\ sv.term
       \/ SHead.s = sv.cur /\ SHead.k = "Msg"
          /\ (~SHead.last \/ sv.pbuf = "closed")
    /\ SStep(sv, Tail(c2s), s2c)

SrvStuck ==
    /\ SrvReady
    /\ SHead.k \notin {"Invoke", "Meta"}
    /\ SHead.s > sv.cur
    /\ SStep([sv EXCEPT !.rdr = "stuck"], c2s, s2c)

SrvMsg ==
    /\ SrvReady
    /\ SHead.s = sv.cur /\ ~sv.term /\ SHead.k = "Msg" /\ SHead.last
    /\ sv.pbuf = "empty"
    /\ SStep([sv EXCEPT !.pbuf = "set", !.rdr = "putting"], Tail(c2s), s2c)

SrvPutDone ==
    /\ sv.rdr = "putting"
    /\ sv.pbuf /= "set"
    /\ SStep([sv EXCEPT !.rdr = "idle"], c2s, s2c)

CtlErr(k) == CASE k = "CloseSend" -> "eof"
               [] k = "Cancel"    -> "ctx"
               [] k = "Close"     -> "closed"

SrvCtl ==
    /\ SrvReady
    /\ SHead.s = sv.cur /\ ~sv.term
    /\ SHead.k \in {"CloseSend", "Cancel", "Close"}
    /\ SStep([sv EXCEPT !.pbuf = "closed",
                        !.pbErr = IF sv.pbuf = "closed" THEN @ ELSE CtlErr(SHead.k),
                        !.recvClosed = @ \/ SHead.k = "CloseSend",
                        !.term = SHead.k /= "CloseSend" \/ sv.sendClosed],
             Tail(c2s), s2c)

ServerReader == SrvInvoke \/ SrvMeta \/ SrvDrop \/ SrvStuck \/ SrvMsg
                \/ SrvPutDone \/ SrvCtl

-----------------------------------------------------------------------------
(* handler: "echo" reads to EOF, then SendAndClose; "error" SendErrors at  *)
(* once; "noread" never reads and ends when its stream is terminated.      *)

HStep(v, q) == SStep(v, c2s, q)

HRecv ==
    /\ sv.pc = "recv"
    /\ sv.pbuf \in {"set", "closed"}
    /\ HStep(IF sv.pbuf = "set" THEN [sv EXCEPT !.pbuf = "empty"]
             ELSE Srv(IF sv.pbErr = "eof" THEN "reply" ELSE "senderr"), s2c)

\* SendAndClose: MsgSend, then CloseSend. A terminated stream fails the send
\* and the handler returns an error, which SendError then ignores.
HReply ==
    /\ sv.pc = "reply"
    /\ tport = "open"
    /\ IF sv.term
       THEN HStep(Srv("senderr"), s2c)
       ELSE CanS /\ HStep(Srv("closesend"), Append(s2c, Pkt("Msg", sv.cur, TRUE)))

HCloseSend ==
    /\ sv.pc = "closesend"
    /\ tport = "open"
    /\ IF sv.term
       THEN HStep(Srv("idle"), s2c)
       ELSE CanS /\ HStep([sv EXCEPT !.pc = "idle", !.sendClosed = TRUE,
                                     !.term = sv.recvClosed],
                          Append(s2c, Pkt("CloseSend", sv.cur, TRUE)))

HSendErr ==
    /\ sv.pc = "senderr"
    /\ tport = "open"
    /\ IF sv.term
       THEN HStep(Srv("idle"), s2c)
       ELSE CanS /\ HStep([sv EXCEPT !.pc = "idle", !.term = TRUE,
                                     !.pbuf = "closed",
                                     !.pbErr = First(@, "closed")],
                          Append(s2c, Pkt("Error", sv.cur, TRUE)))

HWait ==
    /\ sv.pc = "wait"
    /\ sv.term
    /\ HStep(Srv("senderr"), s2c)

Handler == HRecv \/ HReply \/ HCloseSend \/ HSendErr \/ HWait

=============================================================================
