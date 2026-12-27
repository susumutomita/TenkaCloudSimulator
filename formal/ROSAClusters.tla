---------------------- MODULE ROSAClusters ----------------------
EXTENDS Naturals, FiniteSets

\* The home team has two slots, one already occupied. Another team
\* uses the same names and IDs independently. IDs 1 and 2 represent
\* distinct creations, including recreation under the same name.
VARIABLES db, issued, queued, receipt
vars == <<db, issued, queued, receipt>>
Idle == [op |-> "idle"]
Row(i, name, multi, n) ==
    [id |-> i, name |-> name, multi |-> multi, workers |-> n, state |-> "pending"]
Reserved == Row(0, "used", FALSE, 2)
Peer == Row(1, "web", TRUE, 6)
Names(rows) == {r.name : r \in rows}
Find(rows, i) == {r \in rows : r.id = i}
Fits(m, n) == 2 <= n /\ n <= 12 /\ (~m \/ n % 3 = 0)

Init ==
    /\ db = [home |-> {Reserved}, peer |-> {Peer}]
    /\ issued = 0 /\ queued = FALSE /\ receipt = Idle

\* Two POSTs can observe the same free slot. One can wait across
\* other transactions, but must repeat admission at its own commit.
Queue ==
    /\ ~queued /\ issued < 2 /\ Cardinality(db.home) < 2
    /\ queued' = TRUE /\ UNCHANGED <<db, issued, receipt>>

\* Worker values exercise the lower and upper bounds, multiples of
\* three and valid alternatives. A patch cannot supply other fields.
Counts == {1, 2, 3, 4, 6, 12, 13}
Requests ==
    {[op |-> "list", id |-> 0]} \cup
    {[op |-> op, id |-> i] : op \in {"get", "delete"}, i \in 1..2} \cup
    {[op |-> "patch", id |-> i, n |-> n] : i \in 1..2, n \in Counts} \cup
    {[op |-> "add", id |-> 0, name |-> name, multi |-> multi, n |-> n] :
        name \in {"used", "web", "api"}, multi \in BOOLEAN, n \in Counts}

\* The actor comes from the local host. A canceled transaction models
\* failure before commit. A lost reply after commit is a completed write.
Call(q, mode, delayed) ==
    LET own == mode \notin {"disabled", "otherOwner", "foreignTeam"}
        rows == db.home
        hit == Find(rows, q.id)
        valid == CASE q.op = "list" -> TRUE
                   [] q.op = "add" -> /\ Fits(q.multi, q.n)
                                       /\ q.name \notin Names(rows)
                                       /\ Cardinality(rows) < 2
                   [] q.op = "patch" -> \E r \in hit : Fits(r.multi, q.n)
                   [] OTHER -> hit # {}
        ok == own /\ valid /\ mode # "canceled"
        apply == ok /\ mode # "preview"
        after == CASE q.op = "add" -> rows \cup {Row(issued + 1, q.name, q.multi, q.n)}
                   [] q.op = "patch" -> (rows \ hit) \cup {[r EXCEPT !.workers = q.n] : r \in hit}
                   [] q.op = "delete" -> rows \ hit
                   [] OTHER -> rows
        visible == IF q.op = "list" THEN rows ELSE IF q.op = "get" THEN hit ELSE {}
    IN /\ q.op # "add" \/ issued < 2
       /\ db' = IF apply THEN [db EXCEPT !.home = after] ELSE db
       /\ issued' = IF apply /\ q.op = "add" THEN issued + 1 ELSE issued
       /\ queued' = (queued /\ ~delayed)
       /\ receipt' = [op |-> q.op, request |-> q, mode |-> mode, ok |-> ok,
                      old |-> rows, serial |-> issued, returned |-> IF ok THEN visible ELSE {}]

Modes(op) ==
    {"owner", "disabled", "otherOwner", "foreignTeam", "canceled"} \cup
    IF op \in {"add", "delete"} THEN {"preview"} ELSE {}
Next ==
    IF receipt # Idle THEN receipt' = Idle /\ UNCHANGED <<db, issued, queued>>
    ELSE \/ Queue
         \/ \E q \in Requests : \E mode \in Modes(q.op) : Call(q, mode, FALSE)
         \/ queued /\ Call([op |-> "add", id |-> 0, name |-> "web", multi |-> FALSE, n |-> 2], "owner", TRUE)
Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ issued \in 0..2 /\ queued \in BOOLEAN
    /\ Reserved \in db.home /\ \A r \in db.home : r.id \in 0..issued
Isolation == db.peer = {Peer}
OwnerOnly == receipt # Idle =>
    (receipt.mode \in {"disabled", "otherOwner", "foreignTeam"} =>
        ~receipt.ok /\ receipt.returned = {})
Atomic == receipt # Idle =>
    /\ (receipt.mode = "canceled" => ~receipt.ok)
    /\ (~receipt.ok \/ receipt.mode = "preview" =>
            db.home = receipt.old /\ issued = receipt.serial)
Capacity ==
    /\ Cardinality(db.home) <= 2 /\ Cardinality(Names(db.home)) = Cardinality(db.home)
    /\ (receipt.op = "add" => (receipt.ok =>
            receipt.old = {Reserved} /\ receipt.request.name # "used"))
PendingOnly == \A r \in db.home : r.state = "pending"
CountsFor(multi) == IF multi THEN {3, 6, 9, 12} ELSE 2..12
Workers ==
    /\ \A r \in db.home : r.workers \in CountsFor(r.multi)
    /\ (receipt.op = "add" => (receipt.ok =>
            receipt.request.n \in CountsFor(receipt.request.multi)))
ReadScope == receipt # Idle =>
    LET q == receipt.request
    IN /\ (receipt.ok /\ q.op = "list" => receipt.returned = receipt.old)
       /\ (receipt.ok /\ q.op = "get" => receipt.returned = Find(receipt.old, q.id))
       /\ (q.op \in {"get", "list"} => db.home = receipt.old /\ issued = receipt.serial)
Identity == receipt # Idle =>
    LET q == receipt.request
        old == receipt.old
        prior == Find(old, q.id)
    IN /\ (q.op \in {"patch", "delete", "get"} /\ prior = {} => ~receipt.ok)
       /\ (receipt.ok /\ receipt.mode = "owner" =>
            CASE q.op = "add" -> /\ issued = receipt.serial + 1
                                  /\ db.home = old \cup {Row(issued, q.name, q.multi, q.n)}
              [] q.op = "patch" -> /\ issued = receipt.serial
                                    /\ db.home = (old \ prior) \cup
                                        {Row(r.id, r.name, r.multi, q.n) : r \in prior}
              [] q.op = "delete" -> db.home = old \ prior /\ issued = receipt.serial
              [] OTHER -> TRUE)

\* Valid requests must work too. Enumerate permitted counts separately
\* from the arithmetic checks and consider the snapshot at commit time.
Admission == receipt # Idle =>
    LET q == receipt.request
        rows == receipt.old
        hit == Find(rows, q.id)
    IN (receipt.mode \in {"owner", "preview"} /\
        CASE q.op = "add" -> /\ rows = {Reserved} /\ q.name # "used"
                              /\ q.n \in CountsFor(q.multi)
          [] q.op = "patch" -> \E r \in hit : q.n \in CountsFor(r.multi)
          [] q.op = "list" -> TRUE
          [] OTHER -> hit # {}) => receipt.ok
====
