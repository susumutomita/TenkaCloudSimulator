----------------------- MODULE MarketplaceChangeSets -----------------------
\* AWS Marketplace Catalog change sets over SaaS product entities: entity
\* locks while PREPARING, the open change set quota, all-or-nothing
\* settlement at the due time evaluated against the clock, and cancellation
\* only inside the preparation window.
EXTENDS Naturals, FiniteSets
VARIABLES status, target, valid, due, ended, final, rev, clock
vars == <<status, target, valid, due, ended, final, rev, clock>>
Entities == {"e1", "e2", "e3"}
ChangeSets == {"c1", "c2", "c3"}
MaxOpen == 2
Window == 1
MaxClock == 2
Statuses == {"none", "PREPARING", "SUCCEEDED", "FAILED", "CANCELLED"}
Terminal == {"SUCCEEDED", "FAILED", "CANCELLED"}
Open == {c \in ChangeSets : status[c] = "PREPARING"}

Init == /\ status = [c \in ChangeSets |-> "none"] /\ target = [c \in ChangeSets |-> {}]
        /\ valid = [c \in ChangeSets |-> FALSE] /\ due = [c \in ChangeSets |-> 0]
        /\ ended = [c \in ChangeSets |-> 0] /\ final = [c \in ChangeSets |-> "none"]
        /\ rev = [e \in Entities |-> 0] /\ clock = 0

\* StartChangeSet: refused while a target is locked or the quota is used up.
Start(c, t, v) ==
  /\ status[c] = "none" /\ t # {}
  /\ \A o \in Open : t \cap target[o] = {}
  /\ Cardinality(Open) < MaxOpen
  /\ status' = [status EXCEPT ![c] = "PREPARING"] /\ target' = [target EXCEPT ![c] = t]
  /\ valid' = [valid EXCEPT ![c] = v] /\ due' = [due EXCEPT ![c] = clock + Window]
  /\ UNCHANGED <<ended, final, rev, clock>>

Cancel(c) ==
  /\ status[c] = "PREPARING" /\ clock < due[c]
  /\ status' = [status EXCEPT ![c] = "CANCELLED"] /\ ended' = [ended EXCEPT ![c] = clock]
  /\ final' = [final EXCEPT ![c] = IF @ = "none" THEN "CANCELLED" ELSE @]
  /\ UNCHANGED <<target, valid, due, rev, clock>>

\* A due change set is settled by the next request: every change applies, or none.
Settle(c) ==
  /\ status[c] = "PREPARING" /\ clock >= due[c]
  /\ LET s == IF valid[c] THEN "SUCCEEDED" ELSE "FAILED" IN
       /\ status' = [status EXCEPT ![c] = s] /\ final' = [final EXCEPT ![c] = IF @ = "none" THEN s ELSE @]
  /\ ended' = [ended EXCEPT ![c] = due[c]]
  /\ rev' = [e \in Entities |-> IF valid[c] /\ e \in target[c] THEN rev[e] + 1 ELSE rev[e]]
  /\ UNCHANGED <<target, valid, due, clock>>

Tick == /\ clock < MaxClock /\ clock' = clock + 1
        /\ UNCHANGED <<status, target, valid, due, ended, final, rev>>

Next == \/ \E c \in ChangeSets, t \in SUBSET Entities, v \in BOOLEAN : Start(c, t, v)
        \/ \E c \in ChangeSets : Cancel(c) \/ Settle(c)
        \/ Tick \/ UNCHANGED vars

TypeOK == /\ status \in [ChangeSets -> Statuses] /\ target \in [ChangeSets -> SUBSET Entities]
          /\ valid \in [ChangeSets -> BOOLEAN] /\ rev \in [Entities -> Nat] /\ clock \in 0..MaxClock
\* While PREPARING a change set locks its entities against every other change set.
LockExclusive == \A a, b \in Open : a # b => target[a] \cap target[b] = {}
\* At most MaxOpen change sets are open (the documented 250, scaled down).
OpenQuota == Cardinality(Open) <= MaxOpen
\* An entity's revision counts exactly the SUCCEEDED change sets naming it:
\* cancelled and failed change sets apply nothing, successful ones apply all.
OnlySucceededApplied == \A e \in Entities :
  rev[e] = Cardinality({c \in ChangeSets : status[c] = "SUCCEEDED" /\ e \in target[c]})
\* Cancellation happens only before the due time.
CancelledBeforeDue == \A c \in ChangeSets : status[c] = "CANCELLED" => ended[c] < due[c]
\* A settled change set ends at its due time, which is never in the future.
SettledAtDue == \A c \in ChangeSets : status[c] \in {"SUCCEEDED", "FAILED"} => ended[c] = due[c] /\ due[c] <= clock
\* A terminal status never changes: final records the first terminal status.
TerminalStable == \A c \in ChangeSets : final[c] # "none" => status[c] = final[c]
=============================================================================
