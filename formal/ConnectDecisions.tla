------------------------- MODULE ConnectDecisions -------------------------
EXTENDS Naturals
\* SupplyChainLake checks how events and files become committed rows.
\* Here one SKU can be updated repeatedly. An operator retains one revision
\* from a read, even across native changes, actions, deletion and restart.
\* Three names suffice to distinguish the current, retained and next revision.
VARIABLES db, held, last
vars == <<db, held, last>>
Scopes == {"absent", "instance", "dataset"}
Open == {"NotStarted", "InProgress", "PendingResolution"}
Empty(scope) == [scope |-> scope, stock |-> 0, target |-> 0,
                 status |-> "none", rev |-> 0]
Rows == [stock: 0..2, target: 1..2]
NoRow == [stock |-> 0, target |-> 0]
Actions == {"Accept", "ActionTaken"}
Local == {"Instances", "Insights"} \cup Actions
Denied == {"participant", "selected", "foreign"}
Idle == [op |-> "idle", fault |-> "none", before |-> Empty("absent"),
         ticket |-> 0, input |-> NoRow, ok |-> FALSE, shown |-> {}]
Init == /\ db = Empty("absent") /\ held = 0 /\ last = Idle

Fresh == CHOOSE v \in 1..3 : v # db.rev /\ v # held
\* A target change ends the old shortage. A recovered row with no
\* matching history contributes no entry.
OnUpdate(row) ==
    LET same == db.target = row.target /\ db.status # "none"
    IN IF row.stock >= row.target THEN IF same THEN "Completed" ELSE "none"
       ELSE IF same /\ db.status # "Completed" THEN db.status ELSE "NotStarted"
Store(row) ==
    LET status == OnUpdate(row)
    IN [scope |-> "dataset", stock |-> row.stock, target |-> row.target,
        status |-> status, rev |-> IF status = "none" THEN 0 ELSE Fresh]
Manual(op) ==
    [db EXCEPT !.status = IF op = "Accept" THEN "InProgress" ELSE "PendingResolution",
               !.rev = Fresh]
Allowed(op) ==
    CASE op = "Instances" -> TRUE
      [] op = "Insights" -> db.scope = "dataset"
      [] OTHER -> /\ held # 0 /\ held = db.rev
                  /\ (db.status = "NotStarted" \/
                     (op = "ActionTaken" /\ db.status = "InProgress"))
Answer(op, next) ==
    IF op = "Instances" THEN IF next.scope = "absent" THEN {} ELSE {next.scope}
    ELSE IF next.status = "none" THEN {}
    ELSE {<<next.stock, next.target,
            IF next.target > next.stock THEN next.target - next.stock ELSE 0,
            next.status, next.rev>>}

Observe(op, fault, input, ok, shown) ==
    /\ last = Idle
    /\ last' = [op |-> op, fault |-> fault, before |-> db, ticket |-> held,
                input |-> input, ok |-> ok, shown |-> shown]
Request(op, fault) ==
    LET trusted == fault # "participant" /\ fault # "selected" /\ fault # "foreign"
        ok == trusted /\ fault # "badData" /\ fault # "abort" /\ Allowed(op)
        next == IF ok /\ op \in Actions THEN Manual(op) ELSE db
    IN /\ Observe(op, fault, NoRow, ok, IF ok THEN Answer(op, next) ELSE {})
       /\ db' = next
       /\ held' = IF ok /\ op = "Insights" THEN db.rev ELSE held

\* Native changes and local actions each commit or leave the old state intact.
Upsert(row, fault) ==
    /\ db.scope = "dataset"
    /\ Observe("upsert", fault, row, fault = "none", {})
    /\ db' = IF fault = "abort" THEN db ELSE Store(row)
    /\ UNCHANGED held
Lifecycle(op, next) ==
    /\ Observe(op, "none", NoRow, TRUE, {})
    /\ db' = next /\ UNCHANGED held
Next ==
    \/ \E op \in Local : \E f \in Denied \cup {"none"}
          \cup (IF op = "Instances" THEN {} ELSE {"badData"})
          \cup (IF op \in Actions THEN {"abort"} ELSE {}) : Request(op, f)
    \/ \E row \in Rows, f \in {"none", "abort"} : Upsert(row, f)
    \/ db.scope = "absent" /\ Lifecycle("create", Empty("instance"))
    \/ db.scope = "instance" /\ Lifecycle("provision", Empty("dataset"))
    \/ db.scope = "dataset" /\ Lifecycle("delete", Empty("dataset"))
    \/ db.scope = "dataset" /\ Lifecycle("drop", Empty("instance"))
    \/ db.scope # "absent" /\ Lifecycle("remove", Empty("absent"))
    \/ Lifecycle("restart", db)
    \/ /\ last # Idle /\ last' = Idle /\ UNCHANGED <<db, held>>

Op == last.op
Prior == last.before
TypeOK ==
    /\ db \in [scope: Scopes, stock: 0..2, target: 0..2,
               status: Open \cup {"Completed", "none"}, rev: 0..3]
    /\ held \in 0..3
Authority == last.fault \in Denied => ~last.ok
AtomicFailure ==
    /\ (last.fault \in {"abort", "badData"} => ~last.ok)
    /\ (~last.ok /\ Op # "idle" => db = Prior /\ held = last.ticket /\ last.shown = {})
CurrentAction ==
    (Op \in Actions /\ last.fault = "none") =>
        last.ok = (last.ticket = Prior.rev /\ Prior.rev > 0 /\
                   Prior.status \in (IF Op = "Accept" THEN {"NotStarted"}
                                     ELSE {"NotStarted", "InProgress"}))
ActionEffect ==
    (Op \in Actions /\ last.ok) =>
        /\ db.stock = Prior.stock /\ db.target = Prior.target /\ db.scope = Prior.scope
        /\ db.status = (IF Op = "ActionTaken" THEN "PendingResolution" ELSE "InProgress")
SourceEffect ==
    (Op = "upsert" /\ last.fault = "none") =>
        /\ last.ok /\ db.scope = "dataset"
        /\ db.stock = last.input.stock /\ db.target = last.input.target
        /\ db.status =
           CASE db.stock < db.target ->
                  IF Prior.status \in Open /\ db.target = Prior.target
                  THEN Prior.status ELSE "NotStarted"
             [] db.target = Prior.target /\ Prior.status # "none" -> "Completed"
             [] OTHER -> "none"
Revision ==
    /\ (db.status = "none") = (db.rev = 0)
    /\ ((Op \in Actions \cup {"upsert"} /\ last.ok /\ db.rev > 0) =>
         db.rev \notin {Prior.rev, last.ticket})
    /\ (Op # "idle" => held = (IF Op = "Insights" /\ last.ok THEN Prior.rev ELSE last.ticket))
Lifetime ==
    /\ (Op = "restart" => db = Prior)
    /\ (Op \in {"create", "drop"} => db = Empty("instance"))
    /\ (Op \in {"provision", "delete"} => db = Empty("dataset"))
    /\ (Op = "remove" => db = Empty("absent"))
Readback ==
    /\ ((Op \in {"Insights", "Instances"} /\ last.fault = "none") =>
         db = Prior /\ last.ok = (Op = "Instances" \/ Prior.scope = "dataset"))
    /\ ((Op \in Local /\ last.ok) =>
         last.shown =
            CASE Op = "Instances" -> {db.scope} \ {"absent"}
              [] db.rev = 0 -> {}
              [] OTHER -> {<<db.stock, db.target,
                            IF db.status = "Completed" THEN 0 ELSE db.target - db.stock,
                            db.status, db.rev>>})
===========================================================================
