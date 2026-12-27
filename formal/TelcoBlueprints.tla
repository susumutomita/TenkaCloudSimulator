------------------------- MODULE TelcoBlueprints -------------------------
EXTENDS Naturals, Sequences

\* One blueprint name in a lab cluster. Each integer stands for the exact
\* content of its editable file. A second region holds a distinct sentinel
\* under the same name. Regions are symmetric for writes.
Empty == [state |-> "absent", file |-> 0, history |-> <<>>]
Other == [state |-> "APPROVED", file |-> 3, history |-> <<3>>]
Limit == 2
Edits == {"editA", "editB"}
Reads == {"get", "first", "second", "listRevisions"}
Ops == Reads \cup Edits \cup {"create", "propose", "reject", "approve", "delete"}
\* A single bad condition per request. "full" means all other regional
\* slots are taken. "commit" models a transaction that failed at commit.
Faults(op) ==
    {"none", "actor", "team", "project", "cluster", "badInput"}
    \cup (IF op \in Reads THEN {} ELSE {"commit"})
    \cup (IF op = "create" THEN {"source", "full"} ELSE {})

VARIABLES enabled, item, peer, last
vars == <<enabled, item, peer, last>>
Idle == [op |-> "none", fault |-> "none", before |-> Empty,
         success |-> FALSE, shown |-> <<>>]
Init == /\ enabled \in BOOLEAN /\ item = Empty /\ peer = Other /\ last = Idle

Allowed(f) ==
    enabled /\ f # "actor" /\ f # "team" /\ f # "project" /\ f # "cluster"
Legal(op) ==
    CASE op = "create" -> item.state = "absent"
      [] op \in Edits -> item.state \in {"DRAFT", "APPROVED"}
      [] op = "propose" -> item.state = "DRAFT"
      [] op = "reject" -> item.state = "PROPOSED"
      [] op = "approve" -> item.state = "PROPOSED" /\ Len(item.history) < Limit
      [] op = "first" -> Len(item.history) >= 1
      [] op = "second" -> Len(item.history) >= 2
      [] OTHER -> item.state # "absent"

Apply(op) ==
    CASE op = "create" -> [state |-> "DRAFT", file |-> 1, history |-> <<>>]
      [] op \in Edits -> [item EXCEPT !.state = "DRAFT", !.file = IF op = "editA" THEN 1 ELSE 2]
      [] op = "propose" -> [item EXCEPT !.state = "PROPOSED"]
      [] op = "reject" -> [item EXCEPT !.state = "DRAFT"]
      [] op = "approve" -> [item EXCEPT !.state = "APPROVED",
                                       !.history = Append(@, item.file)]
      [] op = "delete" -> Empty
      [] OTHER -> item

\* Represent a revision listing by its ordered sequence of file snapshots.
Read(op) ==
    CASE op = "get" -> <<item.file>>
      [] op = "first" -> <<item.history[1]>>
      [] op = "second" -> <<item.history[2]>>
      [] op = "listRevisions" -> item.history
      [] OTHER -> <<>>

Submit(op, f) ==
    LET permitted == Allowed(f) /\ f # "badInput" /\ f # "source" /\ f # "full"
        ok == permitted /\ Legal(op) /\ f # "commit"
    IN /\ last = Idle
       /\ last' = [op |-> op, fault |-> f, before |-> item,
                   success |-> ok, shown |-> IF ok THEN Read(op) ELSE <<>>]
       /\ item' = IF ok THEN Apply(op) ELSE item
       /\ peer' = peer
       /\ UNCHANGED enabled

\* The launch flag can change on restart. The stored data must survive.
Restart ==
    /\ last = Idle /\ enabled' \in BOOLEAN
    /\ last' = [Idle EXCEPT !.op = "restart", !.before = item]
    /\ item' = item
    /\ UNCHANGED peer
Next ==
    \/ \E op \in Ops : \E f \in Faults(op) : Submit(op, f)
    \/ Restart
    \/ /\ last # Idle /\ last' = Idle /\ UNCHANGED <<enabled, item, peer>>

TypeOK ==
    /\ enabled \in BOOLEAN
    /\ item.state \in {"absent", "DRAFT", "PROPOSED", "APPROVED"}
    /\ item.file \in 0..2
    /\ \A i \in DOMAIN item.history : item.history[i] \in 1..2

\* Define the accepted relation from the previous state, independently of
\* the implementation guards. In particular, never accept a refused write
\* just because no row would change.
Op == last.op
Before == last.before
Request == Op \in Ops
Expected ==
    /\ enabled /\ last.fault = "none"
    /\ CASE Before.state = "absent" -> Op = "create"
         [] Op \in {"first","second"} -> (IF Op = "first" THEN 1 ELSE 2) \in DOMAIN Before.history
         [] Op \in Reads \cup {"delete"} -> TRUE
         [] Before.state = "DRAFT" -> Op \in Edits \cup {"propose"}
         [] Before.state = "PROPOSED" -> Op = "reject" \/ (Op = "approve" /\ Len(Before.history) < Limit)
         [] OTHER -> Op \in Edits

Admission == Request => (last.success = Expected)
Refusal == (Request /\ ~last.success) => (item = Before /\ last.shown = <<>>)
PeerFrame == peer = Other
Reopened == (Op = "restart") => item = Before
Deleted == (Op = "delete" /\ last.success) => item = Empty
Transition ==
    (last.success /\ Op # "delete") =>
        /\ item.state = CASE Op = "propose" -> "PROPOSED"
                          [] Op = "approve" -> "APPROVED"
                          [] Op \in Reads -> Before.state
                          [] OTHER -> "DRAFT"
        /\ item.file = CASE Op \in {"create","editA"} -> 1
                         [] Op = "editB" -> 2
                         [] OTHER -> Before.file
History ==
    (last.success /\ Op # "delete") =>
        /\ Len(item.history) <= Limit
        /\ Len(item.history) = Len(Before.history) + (IF Op = "approve" THEN 1 ELSE 0)
        /\ \A i \in DOMAIN Before.history : item.history[i] = Before.history[i]
        /\ (Op = "approve" => item.history[Len(item.history)] = Before.file)
Readback ==
    (last.success /\ Op \in Reads) =>
        last.shown = CASE Op = "get" -> <<Before.file>>
                       [] Op = "listRevisions" -> Before.history
                       [] OTHER -> <<Before.history[IF Op = "first" THEN 1 ELSE 2]>>
=============================================================================
