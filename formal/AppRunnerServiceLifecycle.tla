------------------------- MODULE AppRunnerServiceLifecycle -------------------------
EXTENDS Naturals, Sequences
VARIABLES clock, ops, op, before, permit, prior, usesCfg, cfgGone, peer, peerSnap, actor
vars == <<clock,ops,op,before,permit,prior,usesCfg,cfgGone,peer,peerSnap,actor>>
Window == 1
Created == <<[type |-> "create", start |-> 0]>>
Operations == {"pause","resume","update","deploy","delete"}
Statuses == {"NONE","OPERATION_IN_PROGRESS","RUNNING","PAUSED","DELETED"}
Documented == [pause |-> {"RUNNING"}, resume |-> {"PAUSED"}, update |-> {"RUNNING"},
               deploy |-> {"RUNNING"}, delete |-> {"RUNNING","PAUSED"}]

Status(h,t) == IF h = <<>> THEN "NONE"
  ELSE LET last == h[Len(h)] IN
       IF t < last.start + Window THEN "OPERATION_IN_PROGRESS"
       ELSE CASE last.type = "pause" -> "PAUSED"
              [] last.type = "delete" -> "DELETED"
              [] OTHER -> "RUNNING"

Allowed(k,s) == CASE k = "pause" -> s = "RUNNING"
                  [] k = "resume" -> s = "PAUSED"
                  [] k = "update" -> s = "RUNNING"
                  [] k = "deploy" -> s = "RUNNING"
                  [] k = "delete" -> s \in {"RUNNING","PAUSED"}
                  [] OTHER -> FALSE

Init == /\ clock = 0 /\ ops = Created /\ op = "none" /\ before = "NONE" /\ permit = FALSE
        /\ prior = Created /\ usesCfg \in BOOLEAN /\ cfgGone = FALSE /\ peer = Created
        /\ peerSnap = Created /\ actor = "none"

Tick == /\ clock < 3 /\ clock' = clock + 1 /\ UNCHANGED <<ops,op,before,permit,prior,usesCfg,cfgGone,peer,peerSnap,actor>>

Operate(k) ==
  LET ok == Allowed(k, Status(ops,clock)) IN
  /\ op' = k /\ before' = Status(ops,clock) /\ permit' = ok /\ prior' = ops
  /\ ops' = IF ok THEN Append(ops, [type |-> k, start |-> clock]) ELSE ops
  /\ actor' = "main" /\ peerSnap' = peer
  /\ UNCHANGED <<clock,usesCfg,cfgGone,peer>>

DeleteConfig ==
  LET inUse == usesCfg /\ Status(ops,clock) # "DELETED" IN
  /\ cfgGone' = IF inUse THEN cfgGone ELSE TRUE
  /\ UNCHANGED <<clock,ops,op,before,permit,prior,usesCfg,peer,peerSnap,actor>>

\* An operation on the same-named service of another Region.
PeerOperate == /\ Len(peer) < 3 /\ peer' = Append(peer, [type |-> "update", start |-> clock]) /\ prior' = ops /\ peerSnap' = peer /\ actor' = "peer"
               /\ UNCHANGED <<clock,ops,op,before,permit,usesCfg,cfgGone>>

Next == Tick \/ PeerOperate \/ (\E k \in Operations : Operate(k)) \/ DeleteConfig \/ UNCHANGED vars

TypeOK == /\ clock \in 0..3 /\ op \in {"none","pause","resume","update","deploy","delete"} /\ before \in Statuses /\ permit \in BOOLEAN
          /\ usesCfg \in BOOLEAN /\ cfgGone \in BOOLEAN /\ Len(ops) >= 1 /\ actor \in {"none","main","peer"} /\ Len(peer) >= 1
RefusedFrame == (op # "none" /\ ~permit) => ops = prior
DeleteIsFinal == \A i \in 1..(Len(ops) - 1) : ops[i].type # "delete"
DocumentedTransitions == (op # "none" /\ permit) => before \in Documented[op]
WindowRespected == (op # "none" /\ permit /\ ops[Len(ops)].start = clock) => Status(ops,clock) = "OPERATION_IN_PROGRESS"
ConfigInUseProtected == (cfgGone /\ usesCfg) => Status(ops,clock) = "DELETED"
PeerFrame == (actor = "main" => peer = peerSnap) /\ (actor = "peer" => ops = prior)
=============================================================================
