------------------------- MODULE EventBridgeRouting -------------------------
EXTENDS Naturals, FiniteSets
VARIABLES state, targets, queue, msgs, delivered, failed, attempts, events, phase, routed, matched, touched
vars == <<state,targets,queue,msgs,delivered,failed,attempts,events,phase,routed,matched,touched>>
Rules == {"r1","r2"}
Targets == {"t1","t2","t3"}
TargetLimit == 2
EventLimit == 2
Counts == [t \in Targets |-> 0]

Init == /\ state = [r \in Rules |-> "none"] /\ targets = [r \in Rules |-> {}]
        /\ queue \in [Targets -> BOOLEAN]
        /\ msgs = Counts /\ delivered = Counts /\ failed = Counts /\ attempts = Counts
        /\ events = 0 /\ phase = "ready" /\ routed = {} /\ matched = {} /\ touched = {}

Quiet == /\ phase' = "ready" /\ routed' = {} /\ matched' = {} /\ touched' = {}

PutRule(r) == /\ state[r] = "none" /\ state' = [state EXCEPT ![r] = "enabled"]
              /\ Quiet /\ UNCHANGED <<targets,queue,msgs,delivered,failed,attempts,events>>

Toggle(r) == /\ state[r] # "none"
             /\ state' = [state EXCEPT ![r] = IF @ = "enabled" THEN "disabled" ELSE "enabled"]
             /\ Quiet /\ UNCHANGED <<targets,queue,msgs,delivered,failed,attempts,events>>

DeleteRule(r) == /\ state[r] # "none" /\ targets[r] = {}
                 /\ state' = [state EXCEPT ![r] = "none"]
                 /\ Quiet /\ UNCHANGED <<targets,queue,msgs,delivered,failed,attempts,events>>

PutTarget(r,t) == /\ state[r] # "none"
                  /\ t \in targets[r] \/ Cardinality(targets[r]) < TargetLimit
                  /\ targets' = [targets EXCEPT ![r] = @ \cup {t}]
                  /\ Quiet /\ UNCHANGED <<state,queue,msgs,delivered,failed,attempts,events>>

RemoveTarget(r,t) == /\ targets' = [targets EXCEPT ![r] = @ \ {t}]
                     /\ Quiet /\ UNCHANGED <<state,queue,msgs,delivered,failed,attempts,events>>

Hit(m) == {r \in Rules : state[r] = "enabled" /\ r \in m}
Reached(m) == UNION {targets[r] : r \in Hit(m)}

PutEvent(m) ==
  /\ events < EventLimit
  /\ events' = events + 1 /\ phase' = "routed"
  /\ matched' = m /\ routed' = Hit(m) /\ touched' = Reached(m)
  /\ msgs' = [t \in Targets |-> IF t \in Reached(m) /\ queue[t] THEN msgs[t] + 1 ELSE msgs[t]]
  /\ delivered' = [t \in Targets |-> IF t \in Reached(m) /\ queue[t] THEN delivered[t] + 1 ELSE delivered[t]]
  /\ failed' = [t \in Targets |-> IF t \in Reached(m) /\ ~queue[t] THEN failed[t] + 1 ELSE failed[t]]
  /\ attempts' = [t \in Targets |-> IF t \in Reached(m) THEN attempts[t] + 1 ELSE attempts[t]]
  /\ UNCHANGED <<state,targets,queue>>

Next == (\E r \in Rules : PutRule(r) \/ Toggle(r) \/ DeleteRule(r))
        \/ (\E r \in Rules, t \in Targets : PutTarget(r,t) \/ RemoveTarget(r,t))
        \/ (\E m \in SUBSET Rules : PutEvent(m))
        \/ UNCHANGED vars

TypeOK == /\ \A r \in Rules : state[r] \in {"none","enabled","disabled"} /\ targets[r] \subseteq Targets
          /\ \A t \in Targets : msgs[t] \in 0..EventLimit * 2 /\ delivered[t] \in 0..EventLimit * 2 /\ failed[t] \in 0..EventLimit * 2 /\ attempts[t] \in 0..EventLimit * 2
          /\ phase \in {"ready","routed"} /\ events \in 0..EventLimit
TargetCap == \A r \in Rules : Cardinality(targets[r]) <= TargetLimit
NoOrphanTargets == \A r \in Rules : state[r] = "none" => targets[r] = {}
QueueHoldsDelivered == \A t \in Targets : msgs[t] = delivered[t]
RecordsCoverAttempts == \A t \in Targets : delivered[t] + failed[t] = attempts[t]
FailedNeverDelivered == \A t \in Targets : ~queue[t] => (delivered[t] = 0 /\ msgs[t] = 0)
OnlyEnabledRoutes == phase = "routed" => \A r \in routed : state[r] = "enabled"
OnlyMatchingRoutes == phase = "routed" => routed \subseteq matched
=============================================================================
