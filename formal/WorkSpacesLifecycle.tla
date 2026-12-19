-------------------------- MODULE WorkSpacesLifecycle --------------------------
\* Amazon WorkSpaces directories and WorkSpaces in one account: registration,
\* creation under the documented default quota, AutoStop start and stop,
\* termination and deregistration, each authorized per request, with a peer
\* Region that holds no directory. Settle steps stand for the engine clock.
EXTENDS Naturals, FiniteSets
CONSTANTS Quota
VARIABLES dir, ws, mode, wreg, ended, last
vars == <<dir, ws, mode, wreg, ended, last>>
state == <<dir, ws, mode, wreg, ended>>

WS == {"w1", "w2"}
Modes == {"AUTO_STOP", "ALWAYS_ON"}
Regions == {"home", "peer"}
Decisions == {"allow", "implicit", "deny"}
Status == {"none", "pending", "available", "stopping", "stopped", "starting", "terminating", "terminated", "gone"}
Ops == {"none", "register", "deregister", "create", "start", "stop", "terminate", "settle"}

Live(w) == ws[w] \notin {"none", "terminated", "gone"}
LiveCount == Cardinality({w \in WS : Live(w)})
Allowed(d) == d = "allow"

Init == /\ dir = "none" /\ ws = [w \in WS |-> "none"] /\ mode = [w \in WS |-> "ALWAYS_ON"]
        /\ wreg = [w \in WS |-> "home"] /\ ended = [w \in WS |-> FALSE]
        /\ last = [op |-> "none", allowed |-> TRUE, changed |-> FALSE]

\* Record the request: allowed observes the decision itself, not the guard.
Record(o, d) == last' = [op |-> o, allowed |-> d = "allow", changed |-> state' # state]

Register(d) == /\ dir = "none"
               /\ dir' = IF Allowed(d) THEN "registering" ELSE dir
               /\ UNCHANGED <<ws, mode, wreg, ended>> /\ Record("register", d)

Deregister(d) == /\ dir' = IF Allowed(d) /\ dir = "registered" /\ \A w \in WS : ~Live(w) THEN "deregistering" ELSE dir
                 /\ UNCHANGED <<ws, mode, wreg, ended>> /\ Record("deregister", d)

Create(w, m, r, d) ==
  LET ok == Allowed(d) /\ r = "home" /\ dir = "registered" /\ LiveCount < Quota
  IN /\ ws[w] = "none"
     /\ ws' = IF ok THEN [ws EXCEPT ![w] = "pending"] ELSE ws
     /\ mode' = IF ok THEN [mode EXCEPT ![w] = m] ELSE mode
     /\ wreg' = IF ok THEN [wreg EXCEPT ![w] = r] ELSE wreg
     /\ UNCHANGED <<dir, ended>> /\ Record("create", d)

Stop(w, d) == /\ ws' = IF Allowed(d) /\ mode[w] = "AUTO_STOP" /\ ws[w] = "available" THEN [ws EXCEPT ![w] = "stopping"] ELSE ws
              /\ UNCHANGED <<dir, mode, wreg, ended>> /\ Record("stop", d)

Start(w, d) == /\ ws' = IF Allowed(d) /\ mode[w] = "AUTO_STOP" /\ ws[w] = "stopped" THEN [ws EXCEPT ![w] = "starting"] ELSE ws
               /\ UNCHANGED <<dir, mode, wreg, ended>> /\ Record("start", d)

Terminate(w, d) ==
  LET ok == Allowed(d) /\ ws[w] \in {"pending", "available", "stopping", "stopped", "starting"}
  IN /\ ws' = IF ok THEN [ws EXCEPT ![w] = "terminating"] ELSE ws
     /\ ended' = IF ok THEN [ended EXCEPT ![w] = TRUE] ELSE ended
     /\ UNCHANGED <<dir, mode, wreg>> /\ Record("terminate", d)

SettleWorkspace(w) ==
  /\ ws[w] \in {"pending", "starting", "stopping", "terminating", "terminated"}
  /\ ws' = [ws EXCEPT ![w] = CASE ws[w] \in {"pending", "starting"} -> "available"
                               [] ws[w] = "stopping" -> "stopped"
                               [] ws[w] = "terminating" -> "terminated"
                               [] OTHER -> "gone"]
  /\ UNCHANGED <<dir, mode, wreg, ended>>
  /\ last' = [op |-> "settle", allowed |-> TRUE, changed |-> TRUE]

SettleDirectory == /\ dir \in {"registering", "deregistering"}
                   /\ dir' = IF dir = "registering" THEN "registered" ELSE "none"
                   /\ UNCHANGED <<ws, mode, wreg, ended>>
                   /\ last' = [op |-> "settle", allowed |-> TRUE, changed |-> TRUE]

Next == \/ \E d \in Decisions : Register(d) \/ Deregister(d)
        \/ \E w \in WS, m \in Modes, r \in Regions, d \in Decisions : Create(w, m, r, d)
        \/ \E w \in WS, d \in Decisions : Stop(w, d) \/ Start(w, d) \/ Terminate(w, d)
        \/ \E w \in WS : SettleWorkspace(w)
        \/ SettleDirectory

TypeOK == /\ dir \in {"none", "registering", "registered", "deregistering"}
          /\ ws \in [WS -> Status] /\ mode \in [WS -> Modes] /\ wreg \in [WS -> Regions]
          /\ ended \in [WS -> BOOLEAN] /\ last.op \in Ops
QuotaRespected == LiveCount <= Quota
NoOrphans == (\E w \in WS : Live(w)) => dir = "registered"
AutoStopOnly == \A w \in WS : ws[w] \in {"stopping", "stopped", "starting"} => mode[w] = "AUTO_STOP"
DeniedChangesNothing == ~last.allowed => ~last.changed
TerminatedIsFinal == \A w \in WS : ended[w] => ws[w] \in {"terminating", "terminated", "gone"}
RegionIsolation == \A w \in WS : Live(w) => wreg[w] = "home"
=============================================================================
