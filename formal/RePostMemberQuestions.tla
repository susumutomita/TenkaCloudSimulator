---------------------- MODULE RePostMemberQuestions ----------------------
\* One channel, two mapped participants and a single question slot. Changes
\* to grants represent completed management calls. RePostAccessBoundary
\* checks the management caller separately.
Users == {"alice", "bob"}
Space == {"none", "role", "admin"}
Channel == {"none", "reader", "asker"}
Blank == [live |-> TRUE, space |-> [u \in Users |-> "none"],
          channel |-> [u \in Users |-> "none"], owner |-> "none"]
Gone == [Blank EXCEPT !.live = FALSE]
Writes == {"ask", "delete"}
Requests == {"memberships", "questions"} \cup Writes
Faults(op) ==
    {"none", "operator", "unmapped", "selection", "team"}
    \cup (IF op = "memberships" THEN {} ELSE {"scope"})
    \cup (IF op \in Writes THEN {"invalid", "commit"} ELSE {})

VARIABLES db, last
vars == <<db, last>>
Idle == [op |-> "idle", user |-> "alice", fault |-> "none",
         before |-> Gone, ok |-> FALSE, shown |-> {}]
Init == /\ db = Blank /\ last = Idle

Manage(op, u, level) ==
    /\ last = Idle
    /\ db.live
    /\ db' = IF op = "space" THEN [db EXCEPT !.space[u] = level]
                             ELSE [db EXCEPT !.channel[u] = level]
    /\ last' = [Idle EXCEPT !.op = op, !.user = u, !.before = db]

Lifecycle(op) ==
    /\ last = Idle
    /\ op \in (IF db.live THEN {"restart", "drop"} ELSE {"restart", "create"})
    /\ db' = CASE op = "restart" -> db
               [] op = "drop" -> Gone
               [] OTHER -> Blank
    /\ last' = [Idle EXCEPT !.op = op, !.before = db]

Trusted(f) == f # "operator" /\ f # "selection" /\ f # "unmapped" /\ f # "team"
Member(u) == db.live /\ db.space[u] # "none"
Reader(u) == Member(u) /\ db.channel[u] # "none"
Asker(u) == Reader(u) /\ db.channel[u] = "asker"
Author(u) == Reader(u) /\ db.owner = u
Permit(op,u) ==
    CASE op = "memberships" -> TRUE
      [] op = "questions" -> Reader(u)
      [] op = "ask" -> Asker(u) /\ db.owner = "none"
      [] OTHER -> Author(u)

\* The observer records just what this participant can see or act on.
View(op,u) ==
    (IF op = "memberships" /\ Member(u) THEN {"space"} ELSE {})
    \cup (IF op = "memberships" /\ Reader(u) THEN {"channel"} ELSE {})
    \cup (IF op \notin Writes /\ Asker(u) THEN {"canAsk"} ELSE {})
    \cup (IF op = "questions" /\ db.owner # "none" THEN {"content"} ELSE {})
    \cup (IF op = "questions" /\ Author(u) THEN {"canDelete"} ELSE {})

Submit(op,u,f) ==
    LET ok == Trusted(f) /\ f # "scope" /\ f # "invalid" /\ f # "commit" /\ Permit(op,u)
        changed == CASE op = "ask" -> [db EXCEPT !.owner = u]
                     [] op = "delete" -> [db EXCEPT !.owner = "none"]
                     [] OTHER -> db
    IN /\ last = Idle
       /\ db' = IF ok THEN changed ELSE db
       /\ last' = [op |-> op, user |-> u, fault |-> f, before |-> db,
                   ok |-> ok, shown |-> IF ok THEN View(op,u) ELSE {}]

Next ==
    \/ \E u \in Users, s \in Space : Manage("space",u,s)
    \/ \E u \in Users, c \in Channel : Manage("channel",u,c)
    \/ \E op \in {"restart","drop","create"} : Lifecycle(op)
    \/ \E op \in Requests, u \in Users : \E f \in Faults(op) : Submit(op,u,f)
    \/ /\ last # Idle /\ last' = Idle /\ UNCHANGED db

Op == last.op
U == last.user
Prior == last.before
InSpace == Prior.live /\ Prior.space[U] \in {"role","admin"}
InChannel == InSpace /\ Prior.channel[U] \in {"reader","asker"}
Owns == Prior.owner = U

TypeOK ==
    /\ db.live \in BOOLEAN /\ db.owner \in Users \cup {"none"}
    /\ db.space \in [Users -> Space] /\ db.channel \in [Users -> Channel]
Lifetime ==
    /\ (Op = "drop" => db = Gone)
    /\ (Op = "create" => db = Blank)
    /\ (Op = "restart" => db = Prior)
    /\ (Op \in {"space","channel"} => db.owner = Prior.owner)
Authority == (Op \in Requests /\ last.fault # "none") => ~last.ok
CurrentGrants ==
    (Op \in Requests /\ last.fault = "none") =>
       last.ok = CASE Op = "memberships" -> TRUE
                   [] ~InChannel -> FALSE
                   [] Op = "questions" -> TRUE
                   [] Op = "ask" -> Prior.channel[U] = "asker" /\ Prior.owner = "none"
                   [] OTHER -> Owns
AtomicRefusal == (Op \in Requests /\ ~last.ok) => (db = Prior /\ last.shown = {})
QuestionState ==
    last.ok => db = CASE Op = "ask" -> [Prior EXCEPT !.owner = U]
                      [] Op = "delete" -> [Prior EXCEPT !.owner = "none"]
                      [] OTHER -> Prior
Visibility ==
    last.ok =>
       /\ ("space" \in last.shown) = (Op = "memberships" /\ InSpace)
       /\ ("channel" \in last.shown) = (Op = "memberships" /\ InChannel)
       /\ ("canAsk" \in last.shown) = (Op \notin Writes /\ InChannel /\ Prior.channel[U] = "asker")
       /\ ("content" \in last.shown) = (Op = "questions" /\ InChannel /\ Prior.owner \in Users)
       /\ ("canDelete" \in last.shown) = (Op = "questions" /\ InChannel /\ Owns)
=============================================================================
