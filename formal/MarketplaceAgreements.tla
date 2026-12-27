------------------------ MODULE MarketplaceAgreements ------------------------
EXTENDS Naturals
\* One local SaaS product, one buyer and a single retained request. A new
\* request after draft expiry replaces the old row atomically. The clock
\* jumps to the draft deadline or to days six and seven of an accepted trial.
VARIABLES db, age, last
vars == <<db, age, last>>
Row(id,token) == [id |-> id, token |-> token, accepted |-> FALSE, cancelled |-> FALSE]
Empty == Row(0,0)
Idle == [op |-> "idle", fault |-> "none", before |-> Empty, days |-> 0,
         ok |-> FALSE, reply |-> <<>>]
Init == /\ db = Empty /\ age = 0 /\ last = Idle

Creates == {"createA","createB"}
Token(op) == IF op = "createA" THEN 1 ELSE 2
Writes == Creates \cup {"accept","cancel"}
Commands == Writes \cup {"request","describe","search","buyer","seller","filtered"}
Denied == {"action","team","region"}
Faults(op) ==
    Denied \cup {"none","invalid"}
    \cup (IF op \in Writes THEN {"abort"} ELSE {})
    \cup (IF op \in Creates THEN {"proposal","mismatch"} ELSE {})
    \cup (IF op \in {"accept","request"} /\ db.id = 2 THEN {"oldId"} ELSE {})
Status(d,t) ==
    CASE ~d.accepted -> "none"
      [] d.cancelled -> "CANCELLED"
      [] t >= 7 -> "EXPIRED"
      [] OTHER -> "ACTIVE"
Current == db.id > 0 /\ (db.accepted \/ age < 1)
Permit(op,f) ==
    /\ f # "action" /\ f # "team" /\ f # "region"
    /\ f # "invalid" /\ f # "abort" /\ f # "proposal" /\ f # "mismatch" /\ f # "oldId"
    /\ CASE op \in Creates -> ~Current \/ db.token = Token(op)
         [] op = "accept" -> Current /\ ~db.accepted
         [] op = "request" -> Current
         [] op = "cancel" -> Status(db,age) = "ACTIVE"
         [] op \in {"describe","buyer"} -> db.accepted
         [] OTHER -> TRUE
Apply(op) ==
    CASE op \in Creates /\ ~Current -> Row(db.id+1,Token(op))
      [] op = "accept" -> [db EXCEPT !.accepted = TRUE]
      [] op = "cancel" -> [db EXCEPT !.cancelled = TRUE]
      [] OTHER -> db
Reply(op,d,t) ==
    LET s == Status(d,t)
    IN CASE op \in Creates -> <<d.id,"DRAFT">>
         [] op = "request" -> <<d.id,IF d.accepted THEN "ACCEPTED" ELSE "DRAFT">>
         [] op = "accept" -> <<d.id>>
         [] op = "describe" -> <<d.id,s>>
         [] op = "search" -> IF d.accepted THEN <<d.id,s>> ELSE <<>>
         [] op = "buyer" -> <<IF s = "ACTIVE" THEN "PROVISIONED" ELSE "DEPROVISIONED">>
         [] op = "seller" /\ s = "ACTIVE" -> <<"users",1>>
         [] OTHER -> <<>>
Call(op,f) ==
    LET ok == Permit(op,f)
        row == IF ok THEN Apply(op) ELSE db
        days == IF row.id # db.id THEN 0 ELSE age
    IN /\ db' = row /\ age' = days
       /\ last' = [op |-> op, fault |-> f, before |-> db, days |-> age,
                   ok |-> ok, reply |-> IF ok THEN Reply(op,row,days) ELSE <<>>]
Advance ==
    /\ (db.id = 1 /\ ~db.accepted /\ age = 0) \/ (db.accepted /\ age < 7)
    /\ age' = IF db.accepted THEN (IF age = 0 THEN 6 ELSE 7) ELSE 1
    /\ db' = db /\ last' = [Idle EXCEPT !.op = "clock", !.before = db, !.days = age]
Restart ==
    /\ db' = db /\ age' = age
    /\ last' = [Idle EXCEPT !.op = "restart", !.before = db, !.days = age]
Next ==
    \/ /\ last = Idle
       /\ (Advance \/ Restart \/ \E op \in Commands : \E f \in Faults(op) : Call(op,f))
    \/ /\ last # Idle /\ last' = Idle /\ UNCHANGED <<db,age>>

Op == last.op
Prior == last.before
Days == last.days
Live == Prior.accepted /\ ~Prior.cancelled /\ Days \in {0,6}
Fresh == Prior.id = 0 \/ (~Prior.accepted /\ Days = 1)
TypeOK ==
    /\ db.id \in 0..2 /\ db.token \in 0..2 /\ age \in {0,1,6,7}
    /\ db.accepted \in BOOLEAN /\ db.cancelled \in BOOLEAN
Authority == last.fault \in Denied => ~last.ok
AtomicFailure ==
    /\ (last.fault # "none" => ~last.ok)
    /\ (Op \in Commands /\ ~last.ok => db = Prior /\ age = Days /\ last.reply = <<>>)
Admission ==
    (Op \in Commands /\ last.fault = "none") =>
        last.ok = CASE Op \in Creates -> Fresh \/ Token(Op) = Prior.token
                    [] Op = "accept" -> Prior.id # 0 /\ Days = 0 /\ ~Prior.accepted
                    [] Op = "cancel" -> Live
                    [] Op = "request" -> ~Fresh
                    [] Op \in {"search","seller","filtered"} -> TRUE
                    [] OTHER -> Prior.accepted
Lifecycle ==
    /\ (last.ok /\ Op \in Creates /\ Fresh => db = Row(Prior.id+1,Token(Op)) /\ age = 0)
    /\ (last.ok /\ Op = "accept" => db = [Prior EXCEPT !.accepted = TRUE] /\ age = 0)
    /\ (last.ok /\ Op = "cancel" => db = [Prior EXCEPT !.cancelled = TRUE] /\ age = Days)
    /\ (Op = "clock" => db = Prior /\ age > Days)
Immutable ==
    (Op = "restart" \/ (last.ok /\ (Op \notin Writes \/ (Op \in Creates /\ ~Fresh)))) =>
        db = Prior /\ age = Days
Expected ==
    IF Prior.cancelled THEN "CANCELLED" ELSE IF Days = 7 THEN "EXPIRED" ELSE "ACTIVE"
Readback ==
    last.ok => last.reply =
        CASE Op \in Creates -> <<db.id,"DRAFT">>
          [] Op = "request" -> <<Prior.id,IF Prior.accepted THEN "ACCEPTED" ELSE "DRAFT">>
          [] Op = "accept" -> <<Prior.id>>
          [] Op \in {"describe","search"} /\ Prior.accepted -> <<Prior.id,Expected>>
          [] Op = "buyer" -> <<IF Live THEN "PROVISIONED" ELSE "DEPROVISIONED">>
          [] Op = "seller" /\ Live -> <<"users",1>>
          [] OTHER -> <<>>
=============================================================================
