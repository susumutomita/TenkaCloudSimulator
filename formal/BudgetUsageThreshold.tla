------------------------- MODULE BudgetUsageThreshold -------------------------
EXTENDS Integers
VARIABLES s, before, event, cause, sample
vars == <<s,before,event,cause,sample>>

\* 0, 1, 2 represent actual bytes below, exactly at, or above one fixed
\* strict threshold. The independent team and actual IAM attachment start
\* populated/absent respectively, so collateral mutations are observable.
State == [live: BOOLEAN, epoch: 1..2, month: 1..2, bytes: 0..2, alarm: BOOLEAN,
          sent: BOOLEAN, count: 0..2, pending: BOOLEAN, applied: BOOLEAN,
          peer: BOOLEAN, view: 0..2]
Initial == [live |-> TRUE, epoch |-> 1, month |-> 1, bytes |-> 0, alarm |-> FALSE,
            sent |-> FALSE, count |-> 0, pending |-> FALSE, applied |-> FALSE,
            peer |-> TRUE, view |-> 0]
Causes == {"ok","budgetDenied","sourceDenied","wrongTeam","badFilter","staleBudget",
           "stalePolicy","writeFault","cancelled","passRoleDenied"}
Events == {"init","evaluate","read","refuse","rollover","delete","recreate","restart","propose","approve"}
Init == /\ s = Initial /\ before = s /\ event = "init" /\ cause = "ok" /\ sample = 0
Step(e,c,x,n) == /\ before' = s /\ event' = e /\ cause' = c /\ sample' = x /\ s' = n
Reject(c,x) == Step("refuse",c,x,s)

Evaluate(c,x) ==
 IF c = "ok" /\ s.live THEN
   LET crossed == x > 1
       deliver == crossed /\ ~s.sent
   IN Step("evaluate",c,x,[s EXCEPT !.bytes = x, !.alarm = crossed,
                   !.sent = @ \/ deliver, !.count = IF deliver THEN @+1 ELSE @,
                   !.pending = @ \/ crossed])
 ELSE Reject(c,x)
Read == Step("read","ok",0,[s EXCEPT !.view = s.bytes])
Propose(c) == IF c = "ok" /\ s.live THEN Step("propose",c,0,s) ELSE Reject(c,0)
Approve == Step("approve","ok",0,s)
Rollover == /\ s.live /\ s.month = 1
            /\ Step("rollover","ok",0,[s EXCEPT !.month = 2, !.sent = FALSE, !.pending = FALSE])
Delete == /\ s.live /\ Step("delete","ok",0,[s EXCEPT !.live = FALSE, !.bytes = 0, !.alarm = FALSE,
                                      !.sent = FALSE, !.count = 0, !.pending = FALSE, !.view = 0])
Recreate == /\ ~s.live /\ s.epoch = 1 /\ Step("recreate","ok",0,[s EXCEPT !.epoch = 2, !.live = TRUE])
Restart == Step("restart","ok",0,s)
Next == (\E c \in Causes, x \in 0..2 : Evaluate(c,x)) \/ (\E c \in {"ok","passRoleDenied"} : Propose(c))
        \/ Read \/ Approve \/ Rollover \/ Delete \/ Recreate \/ Restart
Spec == Init /\ [][Next]_vars

TypeOK == /\ s \in State /\ before \in State /\ event \in Events /\ cause \in Causes /\ sample \in 0..2
Admitted == event \in {"evaluate","propose"} => cause = "ok" /\ before.live
ActualSpend == event = "evaluate" => s.bytes = sample
StrictBoundary == event = "evaluate" => s.alarm = (sample > 1)
DeliveryOnce == event = "evaluate" => s.count = before.count + (IF sample > 1 /\ ~before.sent THEN 1 ELSE 0)
SentUntilRollover == event = "evaluate" => s.sent = (before.sent \/ sample > 1)
PendingOnly == event = "evaluate" => s.pending = (before.pending \/ sample > 1)
NoIAMChange == ~s.applied
MonthReset == event = "rollover" => s.month # before.month /\ ~s.sent /\ ~s.pending /\ s.count = before.count
OnlyObservedRead == event = "read" => s.bytes = before.bytes /\ s.view = before.bytes /\ s.count = before.count
AtomicRefusal == event = "refuse" => s = before
DeleteCleanup == event = "delete" => ~s.live /\ s.bytes = 0 /\ ~s.alarm /\ ~s.sent /\ s.count = 0 /\ ~s.pending
NewGeneration == event = "recreate" => s.live /\ s.epoch # before.epoch /\ s.count = 0
PeerIsolated == s.peer = before.peer
RestartPreserves == event = "restart" => s = before
==============================================================================
