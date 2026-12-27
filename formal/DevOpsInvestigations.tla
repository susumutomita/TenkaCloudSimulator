------------------------ MODULE DevOpsInvestigations ------------------------
EXTENDS Naturals, FiniteSets
\* One team, one agent space, one client token within its lifetime and one
\* alarm. The source can change or disappear between any two calls. The
\* CloudWatchAlarmEvaluation model covers the other supported statistics.
VARIABLES db, alarm, last
vars == <<db, alarm, last>>
Comparisons == {"gt","ge","lt","le"}
Missing == [cmp |-> "none", series |-> 0]
Sources == [cmp: Comparisons, series: 0..3] \cup {Missing}
Empty(live) == [live |-> live, task |-> "none", version |-> 0,
                execution |-> "none", evidence |-> <<>>, finding |-> <<>>]
Blank == Empty(TRUE)
Gone == Empty(FALSE)
Journal == {"asc","desc","evidence","finding","first","second"}
Protected == Journal \cup {"investigate","replay"}
Commands == Protected \cup {"regular","get","executions","cancel","delete"}
Denied == {"action","team","region","space"}
Idle == [op |-> "idle", fault |-> "none", prior |-> Gone, source |-> Missing,
         ok |-> FALSE, shown |-> <<>>]
Init == /\ db = Blank /\ alarm = Missing /\ last = Idle

\* Model one completed minute as [1,3). Times 0 and 3 and a different
\* metric in the same minute must never contribute to the result.
Point(t,v,m) == [at |-> t, value |-> v, matches |-> m]
Points(n) ==
    {Point(0,4,TRUE), Point(3,4,TRUE), Point(1,4,FALSE)}
    \cup (IF n > 0 THEN {Point(1,IF n = 1 THEN 0 ELSE 1,TRUE)} ELSE {})
    \cup (IF n = 3 THEN {Point(2,1,TRUE)} ELSE {})
RECURSIVE Total(_)
Total(points) ==
    IF points = {} THEN 0
    ELSE LET p == CHOOSE x \in points : TRUE IN p.value + Total(points \ {p})
Breach(c,v) ==
    CASE c = "gt" -> v > 1
      [] c = "ge" -> v >= 1
      [] c = "lt" -> v < 1
      [] OTHER -> v <= 1
Complete(a) ==
    LET points == {p \in Points(a.series) : p.matches /\ p.at >= 1 /\ p.at < 3}
        n == Cardinality(points)
        value == Total(points)
        reading == IF n = 0 THEN <<>> ELSE <<value>>
        state == IF n = 0 THEN "INSUFFICIENT_DATA"
                 ELSE IF Breach(a.cmp,value) THEN "ALARM" ELSE "OK"
    IN [Blank EXCEPT !.task = "COMPLETED", !.version = 1, !.execution = "STOPPED",
                     !.evidence = <<"EVIDENCE",n,reading>>,
                     !.finding = <<"FINDING",a.cmp,1,state>>]

\* The agent action and the alarm read are separate current decisions.
\* The saved source ARN remains the authorization target after alarm deletion.
Permit(op,f) ==
    /\ f # "action" /\ f # "team" /\ f # "region" /\ f # "space"
    /\ (f # "source" \/ op \notin Protected)
    /\ f # "invalid" /\ f # "mismatch" /\ f # "cursor" /\ f # "abort"
    /\ db.live
    /\ CASE op = "investigate" -> db.task = "none" /\ alarm # Missing
         [] op = "regular" -> db.task = "none"
         [] op = "cancel" -> db.task = "PENDING_START"
         [] op = "replay" \/ op \in Journal -> db.task = "COMPLETED"
         [] op = "delete" -> TRUE
         [] OTHER -> db.task # "none"
Apply(op) ==
    CASE op = "investigate" -> Complete(alarm)
      [] op = "regular" -> [db EXCEPT !.task = "PENDING_START", !.version = 1]
      [] op = "cancel" -> [db EXCEPT !.task = "CANCELED", !.version = 2]
      [] op = "delete" -> Gone
      [] OTHER -> db
Reply(op,d) ==
    CASE op = "asc" -> <<d.evidence,d.finding>>
      [] op = "desc" -> <<d.finding,d.evidence>>
      [] op \in {"evidence","first"} -> <<d.evidence>>
      [] op \in {"finding","second"} -> <<d.finding>>
      [] op = "executions" -> IF d.execution = "none" THEN <<>> ELSE <<d.execution>>
      [] op = "delete" -> <<>>
      [] OTHER -> <<d.task,d.version>>
Call(op,f) ==
    LET ok == Permit(op,f)
        result == IF ok THEN Apply(op) ELSE db
    IN /\ last = Idle
       /\ db' = result /\ alarm' = alarm
       /\ last' = [op |-> op, fault |-> f, prior |-> db, source |-> alarm,
                   ok |-> ok, shown |-> IF ok THEN Reply(op,result) ELSE <<>>]
Inputs(op) ==
    Denied \cup {"none","source","invalid"}
    \cup (IF op \in Journal THEN {"cursor"} ELSE {})
    \cup (IF op = "replay" THEN {"mismatch"} ELSE {})
    \cup (IF op \in {"regular","investigate","cancel","delete"} THEN {"abort"} ELSE {})
Next ==
    \/ \E op \in Commands : \E f \in Inputs(op) :
         /\ (op \in {"investigate","regular"} => db.task = "none")
         /\ (op = "cancel" => db.task # "CANCELED")
         /\ (op = "delete" => db.live)
         /\ Call(op,f)
    \/ /\ last = Idle /\ alarm' \in Sources /\ db' = db
       /\ last' = [Idle EXCEPT !.op = "source", !.prior = db]
    \/ /\ last = Idle /\ UNCHANGED <<db,alarm>>
       /\ last' = [Idle EXCEPT !.op = "restart", !.prior = db]
    \/ /\ last # Idle /\ last' = Idle /\ UNCHANGED <<db,alarm>>

Op == last.op
Prior == last.prior
A == last.source
TypeOK ==
    /\ alarm \in Sources /\ db.live \in BOOLEAN /\ db.version \in 0..2
    /\ db.task \in {"none","PENDING_START","COMPLETED","CANCELED"}
    /\ db.execution \in {"none","STOPPED"}
Authority ==
    /\ (last.fault \in Denied => ~last.ok)
    /\ (Op \in Protected /\ last.fault = "source" => ~last.ok)
AtomicFailure ==
    /\ (last.fault \in {"invalid","mismatch","cursor","abort"} => ~last.ok)
    /\ (Op \in Commands /\ ~last.ok => db = Prior /\ last.shown = <<>>)
Admission ==
    (Op \in Commands /\ (last.fault = "none" \/
       (last.fault = "source" /\ Op \notin Protected))) =>
        last.ok = (Prior.live /\
            CASE Op = "investigate" -> A.cmp \in Comparisons
              [] Op \in {"regular","delete"} -> TRUE
              [] Op \in {"get","executions"} -> Prior.version > 0
              [] Op = "cancel" -> Prior.task = "PENDING_START"
              [] OTHER -> Prior.execution = "STOPPED")
\* Series 0 has no matching point. Series 1 has a genuine zero, 2 has
\* one point at the threshold and 3 has two points totalling two.
Expected ==
    CASE A.series = 0 -> "INSUFFICIENT_DATA"
      [] A.series = 1 -> IF A.cmp \in {"lt","le"} THEN "ALARM" ELSE "OK"
      [] A.series = 2 -> IF A.cmp \in {"ge","le"} THEN "ALARM" ELSE "OK"
      [] OTHER -> IF A.cmp \in {"gt","ge"} THEN "ALARM" ELSE "OK"
Evidence ==
    (Op = "investigate" /\ last.ok) =>
       db.evidence = <<"EVIDENCE", CASE A.series = 0 -> 0 [] A.series = 3 -> 2 [] OTHER -> 1,
                       IF A.series = 0 THEN <<>> ELSE <<A.series - 1>>>>
Finding ==
    (Op = "investigate" /\ last.ok) => db.finding = <<"FINDING",A.cmp,1,Expected>>
TaskState ==
    /\ (Op = "investigate" /\ last.ok =>
          db.live /\ db.task = "COMPLETED" /\ db.version = 1 /\ db.execution = "STOPPED")
    /\ (Op = "regular" /\ last.ok => db = [Blank EXCEPT !.task = "PENDING_START", !.version = 1])
    /\ (Op = "cancel" /\ last.ok => db = [Blank EXCEPT !.task = "CANCELED", !.version = 2])
    /\ (Op = "delete" /\ last.ok => db = Gone)
Immutable ==
    /\ (Op \in Commands => alarm = A)
    /\ (Op \in Journal \cup {"source","restart","get","executions","replay"} => db = Prior)
Readback ==
    (Op \in Commands /\ last.ok) =>
       last.shown =
         CASE Op = "delete" -> <<>>
           [] Op = "executions" -> IF Prior.task = "COMPLETED" THEN <<"STOPPED">> ELSE <<>>
           [] Op = "asc" -> <<Prior.evidence,Prior.finding>>
           [] Op = "desc" -> <<Prior.finding,Prior.evidence>>
           [] Op \in {"first","evidence"} -> <<Prior.evidence>>
           [] Op \in {"second","finding"} -> <<Prior.finding>>
           [] OTHER -> <<db.task,db.version>>
=============================================================================
