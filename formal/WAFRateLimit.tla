---------------------------- MODULE WAFRateLimit ----------------------------
\* One rate-based rule of a web ACL that aggregates on the client address. Time
\* is counted in slots, the time between two checks of the rate. A request reads
\* the web ACL first and is counted in a later transaction, so the rule can
\* change between the two.
EXTENDS Integers, FiniteSets
CONSTANTS Addresses, Limit, Window, Longest, LastSlot, MaxPerSlot
ASSUME Limit \in Nat /\ Window \in 1..Longest
Slots == 0..LastSlot
None == "none"
VARIABLES now, revision, reading, rows, inserted, history, decision, expected
vars == <<now, revision, reading, rows, inserted, history, decision, expected>>
Empty == [a \in Addresses |-> [s \in Slots |-> 0]]

RECURSIVE Sum(_, _, _)
Sum(counts, first, last) == IF first > last THEN 0 ELSE
    (IF first \in Slots THEN counts[first] ELSE 0) + Sum(counts, first + 1, last)
\* The stored counts decide. The history is every request that the present rule
\* saw, which no action of the store deletes: the oracle of the decision.
Limited(a) == Sum(rows[a], now - Window, now - 1) > Limit
OverLimit(a) == Sum(history[a], now - Window, now - 1) > Limit

Init == /\ now = 0 /\ revision = 0 /\ reading = [a \in Addresses |-> None]
        /\ rows = Empty /\ history = Empty /\ inserted = 0
        /\ decision = FALSE /\ expected = FALSE
Tick == /\ now < LastSlot /\ now' = now + 1
        /\ UNCHANGED <<revision, reading, rows, inserted, history, decision, expected>>
ReadACL(a) == /\ reading[a] = None /\ reading' = [reading EXCEPT ![a] = "present"]
              /\ UNCHANGED <<now, revision, rows, inserted, history, decision, expected>>
Purged(counts) == [a \in Addresses |-> [s \in Slots |-> IF s < now - Longest THEN 0 ELSE counts[a][s]]]
Counted(a) == [rows EXCEPT ![a][now] = @ + 1]
CountRequest(a) ==
    /\ reading[a] = "present" /\ history[a][now] < MaxPerSlot
    /\ rows' = IF rows[a][now] = 0 THEN Purged(Counted(a)) ELSE Counted(a)
    /\ inserted' = IF rows[a][now] = 0 THEN now ELSE inserted
    /\ history' = [history EXCEPT ![a][now] = @ + 1]
    /\ decision' = Limited(a) /\ expected' = OverLimit(a)
    /\ reading' = [reading EXCEPT ![a] = None]
    /\ UNCHANGED <<now, revision>>
\* The statement that this request read is gone, so it counts for no rule.
CountStale(a) ==
    /\ reading[a] = "stale" /\ UNCHANGED rows
    /\ reading' = [reading EXCEPT ![a] = None]
    /\ UNCHANGED <<now, revision, inserted, history, decision, expected>>
ChangeRule == /\ revision = 0 /\ revision' = 1
              /\ rows' = Empty /\ history' = Empty
              /\ reading' = [a \in Addresses |-> IF reading[a] = "present" THEN "stale" ELSE reading[a]]
              /\ UNCHANGED <<now, inserted, decision, expected>>
Next == \/ Tick \/ ChangeRule
        \/ \E a \in Addresses: ReadACL(a) \/ CountRequest(a) \/ CountStale(a)
Spec == Init /\ [][Next]_vars

TypeOK == /\ now \in Slots /\ revision \in 0..1 /\ inserted \in Slots
          /\ reading \in [Addresses -> {None, "present", "stale"}]
          /\ rows \in [Addresses -> [Slots -> 0..MaxPerSlot]]
          /\ history \in [Addresses -> [Slots -> 0..MaxPerSlot]]
          /\ decision \in BOOLEAN /\ expected \in BOOLEAN
\* A request is refused exactly when its address passed the limit in the window
\* that ended at the last check.
DecisionFollowsWindow == decision = expected
\* No other rule, address or refused request makes a count wrong.
CountsAreRequests == \A a \in Addresses, s \in Slots:
    rows[a][s] = history[a][s] \/ (rows[a][s] = 0 /\ s < now - Longest)
OldCountsGo == \A a \in Addresses, s \in Slots: s < inserted - Longest => rows[a][s] = 0
=============================================================================
