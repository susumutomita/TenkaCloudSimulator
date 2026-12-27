----------------------- MODULE CodeCatalystProjects -----------------------
EXTENDS Naturals

\* A name is absent (0), created (1), or has an edited description (2).
\* The fixture supplies one existing project and one workflow. The second
\* name can be created locally but must never see that workflow.
Names == {"demo", "other"}
Empty == [loaded |-> FALSE, space |-> 0,
          projects |-> [p \in Names |-> 0], workflows |-> {}]
Fixture == [Empty EXCEPT !.loaded = TRUE, !.space = 1,
                         !.projects["demo"] = 1, !.workflows = {"demo"}]
Writes == {"create", "edit", "delete", "editSpace", "deleteSpace"}
Ops == Writes \cup {"listWorkflows", "getWorkflow", "startRun"}
Faults(op) ==
    {"none", "team", "credential", "selection", "invalid"}
    \cup IF op \in Writes THEN {"commit"} ELSE {}

VARIABLES db, last
vars == <<db, last>>
Idle == [op |-> "idle", name |-> "demo", fault |-> "none",
         before |-> Empty, result |-> "idle", shown |-> {}]
Init == /\ db = Empty /\ last = Idle

\* The import receipt and the data belong to the same transaction.
Open(mode) ==
    /\ last = Idle
    /\ db' = IF mode = "fixture" /\ ~db.loaded THEN Fixture ELSE db
    /\ last' = [Idle EXCEPT !.op = "open", !.fault = mode, !.before = db]

Allowed(f) == f # "team" /\ f # "credential" /\ f # "selection"
Legal(op, p) ==
    /\ db.space # 0
    /\ CASE op = "editSpace" -> TRUE
         [] op = "deleteSpace" -> \A q \in Names : db.projects[q] = 0
         [] op = "create" -> db.projects[p] = 0
         [] op = "getWorkflow" -> p \in db.workflows
         [] op = "startRun" -> FALSE
         [] OTHER -> db.projects[p] # 0

Apply(op, p) ==
    CASE op = "create" -> [db EXCEPT !.projects[p] = 1]
      [] op = "edit" -> [db EXCEPT !.projects[p] = 2]
      [] op = "delete" -> [db EXCEPT !.projects[p] = 0, !.workflows = @ \ {p}]
      [] op = "editSpace" -> [db EXCEPT !.space = 2]
      [] op = "deleteSpace" -> [db EXCEPT !.space = 0]
      [] OTHER -> db

Submit(op, p, f) ==
    LET ok == Allowed(f) /\ f # "invalid" /\ Legal(op, p) /\ f # "commit"
        view == IF ok /\ op \in {"listWorkflows", "getWorkflow"} THEN db.workflows \cap {p} ELSE {}
    IN /\ last = Idle
       /\ db' = IF ok THEN Apply(op, p) ELSE db
       /\ last' = [op |-> op, name |-> p, fault |-> f, before |-> db,
                   result |-> IF ~Allowed(f) THEN "denied" ELSE IF ok THEN "ok" ELSE "refused",
                   shown |-> view]

Next ==
    \/ \E mode \in {"fixture", "omitted", "malformed", "rollback"} : Open(mode)
    \/ \E op \in Ops, p \in Names : \E f \in Faults(op) : Submit(op, p, f)
    \/ /\ last # Idle /\ last' = Idle /\ UNCHANGED db

TypeOK ==
    /\ db.loaded \in BOOLEAN /\ db.space \in 0..2
    /\ db.projects \in [Names -> 0..2] /\ db.workflows \subseteq Names

Op == last.op
P == last.name
Before == last.before
Success == last.result = "ok"
Existing == {q \in Names : Before.projects[q] # 0}

ImportOnce ==
    Op = "open" => db = IF Before = Empty /\ last.fault = "fixture" THEN Fixture ELSE Before
Authority ==
    (Op \in Ops /\ last.fault \in {"credential", "selection", "team"}) => last.result = "denied"
Expected ==
    /\ last.fault = "none" /\ Before.space > 0
    /\ CASE Op = "editSpace" -> TRUE
         [] Op = "deleteSpace" -> Existing = {}
         [] P \notin Existing -> Op = "create"
         [] Op = "getWorkflow" -> P \in Before.workflows
         [] OTHER -> Op \in {"edit", "delete", "listWorkflows"}
Admission == Op \in Ops => (Success = Expected)
AtomicFailure == (Op \in Ops /\ ~Success) => (db = Before /\ last.shown = {})
SpaceState ==
    Success =>
        /\ db.loaded
        /\ db.space = CASE Op = "deleteSpace" -> 0
                        [] Op = "editSpace" -> 2
                        [] OTHER -> Before.space
ProjectState ==
    Success => \A q \in Names :
        db.projects[q] = CASE q # P -> Before.projects[q]
                           [] Op = "create" -> 1
                           [] Op = "edit" -> 2
                           [] Op = "delete" -> 0
                           [] OTHER -> Before.projects[q]
WorkflowLifetime ==
    Success => \A q \in Names :
        (q \in db.workflows) = (q \in Before.workflows /\ ~(q = P /\ Op = "delete"))
Readback ==
    Success => last.shown = IF Op \notin Writes /\ P \in Before.workflows THEN {P} ELSE {}
=============================================================================
