------------------- MODULE ApplicationScalingScheduleRecovery -------------------
EXTENDS Naturals, FiniteSets, Sequences
\* The first two actions have one due instant and different names. Their bounds
\* are independently valid when saved. A raises the lower bound to 6, making
\* B's upper bound of 5 impossible. C has a later instant and raises the lower
\* bound to 8. A separate target has its own due action.
Ids == 1..3
Due(i) == IF i = 3 THEN 2 ELSE 1
Initial == [state |-> [i \in Ids |-> "pending"], entries |-> <<>>, floor |-> 1,
            capacity |-> 4, peerDone |-> FALSE, peerCapacity |-> 2, policyAt |-> 0]
VARIABLES store, now, tick, phase, quota, audit
vars == <<store,now,tick,phase,quota,audit>>
Mark(op,id) == audit' = [op |-> op, id |-> id, before |-> store, at |-> tick]
Init == /\ store = Initial /\ now = 0 /\ tick = 0 /\ phase = "idle" /\ quota = 0
        /\ audit = [op |-> "init", id |-> 0, before |-> Initial, at |-> 0]
Ready(s,t) == {i \in Ids : s.state[i] = "pending" /\ Due(i) <= t}
Oldest(s,t,i) == /\ i \in Ready(s,t)
                 /\ \A j \in Ready(s,t) : i <= j
Clock == /\ now < 2 /\ now' = now + 1 /\ Mark("clock",0)
         /\ UNCHANGED <<store,tick,phase,quota>>
Poll == /\ phase = "idle" /\ now > 0 /\ phase' = "main" /\ tick' = now
        /\ quota' = Cardinality(Ready(store,now)) + 1 /\ Mark("poll",0) /\ UNCHANGED <<now,store>>
Finish(i) ==
    LET invalid == i = 2 /\ store.floor > 5
        status == IF invalid THEN "Failed" ELSE "Successful"
        nextFloor == CASE i = 1 -> 6 [] i = 3 -> 8 [] OTHER -> store.floor
        nextCap == IF invalid THEN store.capacity ELSE nextFloor
    IN [store EXCEPT !.state[i] = status, !.entries = Append(@, <<i,status>>),
                     !.floor = nextFloor, !.capacity = nextCap]
Work(i) == /\ phase = "main" /\ quota > 0 /\ Oldest(store,tick,i)
           /\ store' = Finish(i) /\ quota' = quota - 1 /\ Mark("apply",i)
           /\ UNCHANGED <<now,tick,phase>>
\* A fresh in-transaction check must observe an empty due queue before tracking.
Evaluate == /\ phase = "main" /\ Ready(store,tick) = {} /\ phase' = "peer"
            /\ store' = [store EXCEPT !.policyAt = tick] /\ Mark("evaluate",0)
            /\ UNCHANGED <<now,tick,quota>>
Fault == /\ phase = "main" /\ Ready(store,tick) # {}
         /\ store' = store /\ phase' = "peer" /\ Mark("fault",0)
         /\ UNCHANGED <<now,tick,quota>>
Interrupt == /\ phase \in {"main","peer"} /\ phase' = "idle" /\ quota' = 0
             /\ store' = store /\ Mark("interrupt",0) /\ UNCHANGED <<now,tick>>
Peer == /\ phase = "peer" /\ phase' = "idle"
        /\ store' = IF ~store.peerDone THEN [store EXCEPT !.peerDone = TRUE, !.peerCapacity = 4] ELSE store
        /\ Mark("peer",0) /\ UNCHANGED <<now,tick,quota>>
Next == Clock \/ Poll \/ (\E i \in Ids : Work(i)) \/ Evaluate \/ Fault \/ Interrupt \/ Peer
        \/ UNCHANGED vars

TypeOK == /\ now \in 0..2 /\ tick \in 0..2 /\ quota \in 0..4 /\ phase \in {"idle","main","peer"}
          /\ store.state \in [Ids -> {"pending","Successful","Failed"}] /\ store.capacity \in 1..10
          /\ store.floor \in 1..10 /\ store.peerDone \in BOOLEAN /\ store.peerCapacity \in 1..10
          /\ store.policyAt \in 0..2
ObservedTimeOnly == audit.op \in {"clock","poll"} => store = audit.before
DueNameOrder == audit.op = "apply" =>
                /\ Due(audit.id) <= audit.at /\ audit.before.state[audit.id] = "pending"
                /\ \A j \in Ids : (Due(j) <= audit.at /\ audit.before.state[j] = "pending") => audit.id <= j
ReceiptAndAck == audit.op = "apply" =>
                 /\ store.entries = Append(audit.before.entries, <<audit.id,store.state[audit.id]>>)
                 /\ store.state[audit.id] # "pending"
                 /\ \A j \in Ids \ {audit.id} : store.state[j] = audit.before.state[j]
FailedBoundsKeepCapacity == audit.op = "apply" /\ audit.id = 2 =>
                            /\ store.state[2] = "Failed" /\ store.floor = audit.before.floor
                            /\ store.capacity = audit.before.capacity
SuccessChangesCapacity == audit.op = "apply" /\ audit.id # 2 =>
                          /\ store.state[audit.id] = "Successful"
                          /\ store.floor = (IF audit.id = 1 THEN 6 ELSE 8) /\ store.capacity = store.floor
PriorWorkDurable == audit.op \in {"fault","interrupt"} => store = audit.before
NextTargetAfterFault == audit.op = "fault" => phase = "peer"
PolicyAfterDrain == audit.op = "evaluate" =>
                    /\ Ready(audit.before,audit.at) = {} /\ store.policyAt = audit.at
PeerFrame == /\ (audit.op = "peer" => store = [audit.before EXCEPT !.peerDone = TRUE, !.peerCapacity = 4])
             /\ (audit.op # "peer" => store.peerDone = audit.before.peerDone /\ store.peerCapacity = audit.before.peerCapacity)
=============================================================================
