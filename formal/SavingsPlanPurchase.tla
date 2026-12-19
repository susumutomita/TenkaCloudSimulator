------------------------- MODULE SavingsPlanPurchase -------------------------
EXTENDS Naturals, FiniteSets
VARIABLES clock, plans, returns
vars == <<clock,plans,returns>>
Slots == {1,2}
Offerings == {"o1"}
Window == 1
Term == 3
Limit == 1
Absent == [st |-> "none", off |-> "none", start |-> 0, tok |-> 0, retAt |-> 0, delAt |-> 0, immediate |-> FALSE]
Init == clock=0 /\ plans=[s \in Slots |-> Absent] /\ returns=0

Taken(t) == t # 0 /\ \E s \in Slots : plans[s].tok = t
Eff(p) == IF p.st \in {"queued","active"}
          THEN (IF clock >= p.start + Term THEN "retired"
                ELSE IF clock >= p.start THEN "active" ELSE "queued")
          ELSE p.st

Create(s, off, tok, delay) ==
  /\ plans[s].st = "none"
  /\ off \in Offerings
  /\ ~Taken(tok)
  /\ plans' = [plans EXCEPT ![s] = [st |-> IF delay > 0 THEN "queued" ELSE "active", off |-> off,
        start |-> clock + delay, tok |-> tok, retAt |-> 0, delAt |-> 0, immediate |-> (delay = 0)]]
  /\ UNCHANGED <<clock,returns>>

DeleteQueued(s) ==
  /\ Eff(plans[s]) = "queued"
  /\ plans' = [plans EXCEPT ![s].st = "deleted", ![s].delAt = clock]
  /\ UNCHANGED <<clock,returns>>

Return(s) ==
  /\ Eff(plans[s]) = "active"
  /\ clock <= plans[s].start + Window
  /\ returns < Limit
  /\ plans' = [plans EXCEPT ![s].st = "returned", ![s].retAt = clock]
  /\ returns' = returns + 1
  /\ UNCHANGED clock

Tick == /\ clock < 5 /\ clock' = clock + 1 /\ UNCHANGED <<plans,returns>>

Next == Tick \/ (\E s \in Slots, off \in Offerings \cup {"ghost"}, t \in 0..2, d \in 0..2 : Create(s, off, t, d))
        \/ (\E s \in Slots : DeleteQueued(s) \/ Return(s)) \/ UNCHANGED vars

TypeOK == /\ clock \in 0..5 /\ returns \in 0..2
          /\ \A s \in Slots : plans[s].st \in {"none","queued","active","deleted","returned"}
OnlyCatalogOfferings == \A s \in Slots : plans[s].st # "none" => plans[s].off \in Offerings
TokenOnce == \A t \in 1..2 : Cardinality({s \in Slots : plans[s].tok = t}) <= 1
DeletedBeforeStart == \A s \in Slots : plans[s].st = "deleted" => plans[s].delAt < plans[s].start
ReturnWindow == \A s \in Slots : plans[s].st = "returned" =>
                  (plans[s].retAt >= plans[s].start /\ plans[s].retAt <= plans[s].start + Window
                   /\ plans[s].retAt < plans[s].start + Term)
ReturnLimit == returns <= Limit /\ returns = Cardinality({s \in Slots : plans[s].st = "returned"})
StoredStateOnlyByRequests == \A s \in Slots : plans[s].st = "active" => plans[s].immediate
=============================================================================
