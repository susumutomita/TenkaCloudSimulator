------------------------ MODULE CognitoPasswordFamilies ------------------------
EXTENDS Naturals, Sequences, FiniteSets
CONSTANT None
VARIABLES trace, step, db, clock, issued, phase, txn, last

Teams == {"H","P"}
Q(op) == [op |-> op, team |-> "H", perimeter |-> "H", signed |-> FALSE, right |-> TRUE,
  client |-> "C", digestTeam |-> "H", old |-> FALSE, pass |-> TRUE, family |-> "A", slot |-> "A0", use |-> "access",
  key |-> "access", scope |-> TRUE, at |-> 0, fault |-> "ok", expect |-> "ok"]
Reject(q) == [q EXCEPT !.expect="denied"]
Admin(op) == [Q(op) EXCEPT !.signed=TRUE]
Login(f,slot) == [Q("login") EXCEPT !.family=f,!.slot=slot]
Renew(f,slot) == [Q("refresh") EXCEPT !.family=f,!.slot=slot]
Get(slot) == [Q("get") EXCEPT !.slot=slot]
Check(slot) == [Get(slot) EXCEPT !.op="offline"]
Revoke(f) == [Q("revoke") EXCEPT !.family=f]
Clock(t) == [Q("time") EXCEPT !.at=t]
Peer(q) == [q EXCEPT !.team="P",!.perimeter="P",!.digestTeam="P"]
Signup == Q("signup")
Confirm == Admin("confirm")
A == Login("A","A0")
B == Login("B","B0")
A1 == Renew("A","A1")
SeedPeer == <<Peer(Signup),Peer(Confirm),Peer(Login("A","P0")),Peer(Get("P0"))>>
Both == SeedPeer \o <<Signup,Confirm,A,B>>
Survivor == <<Get("B0"),Peer(Get("P0"))>>
Scopes == SeedPeer \o <<Signup,Reject(A),Reject([Confirm EXCEPT !.signed=FALSE]),
 Reject([Confirm EXCEPT !.right=FALSE]),Confirm,Reject([A EXCEPT !.pass=FALSE]),Reject([A EXCEPT !.signed=TRUE]),
 Reject([A EXCEPT !.client="SAML"]),Reject([A EXCEPT !.client="other"]),Reject([A EXCEPT !.perimeter="P"]),A,
 [Check("A0") EXCEPT !.use="id",!.key="id"],Reject([Check("A0") EXCEPT !.use="id",!.key="access"]),
 Reject([Get("A0") EXCEPT !.scope=FALSE]),Reject([Get("A0") EXCEPT !.use="id",!.key="id"]),
 Reject([Get("A0") EXCEPT !.use="refresh",!.key="none"]),Reject([Get("A0") EXCEPT !.key="id"]),
 Reject(Peer(Get("A0"))),Reject([A1 EXCEPT !.client="other"]),Reject([A1 EXCEPT !.digestTeam="P"]),Reject([Revoke("A") EXCEPT !.client="other"]),
 Get("A0"),Peer(Get("P0"))>>
Lifetime == Both \o <<A1,Get("A0"),Get("A1"),Revoke("A"),Check("A0"),Check("A1"),
 Reject(Get("A0")),Reject(Get("A1")),Reject(A1),Q("restart"),Reject(Get("A0")),Get("B0"),
 Revoke("A"),Peer(Get("P0"))>>
Timing == Both \o <<Clock(2),Reject(Get("A0")),A1,Get("A1"),Clock(3),
 Renew("B","B1"),Renew("A","A2"),Clock(4),Reject(A1),Reject(Renew("B","B2")),
 Get("A2"),Get("B1"),Revoke("A"),Reject(Get("A2")),Check("A2"),Get("B1"),Clock(5),Reject(Get("B1")),Reject(Check("B1"))>>
Retire(what) == Both \o <<Q(what),Reject(Get("A0")),Reject(A1),Check("A0"),
   Q("recreate"),Reject(Get("B0")),Reject(Renew("B","B1")),Login("A","N0"),Get("N0"),Reject(Get("A0")),Reject([Renew("A","A1") EXCEPT !.old=TRUE]),Renew("A","N1"),Get("N1"),Peer(Get("P0"))>>
Fault(q,f) == [q EXCEPT !.fault=f,!.expect=f]
Broken(op,f) ==
 LET q == IF op="login" THEN B ELSE Revoke("A")
     before == IF op="login" THEN SeedPeer \o <<Signup,Confirm,A>> ELSE Both
     read == IF op="login" THEN Get("A0") ELSE IF f="lost" THEN Reject(Get("A0")) ELSE Get("A0")
     retry == IF op="login" /\ f="lost" THEN Login("D","D0") ELSE q
 IN before \o <<Fault(q,f),read,retry,IF op="login" THEN Get(IF f="lost" THEN "D0" ELSE "B0") ELSE Reject(Get("A0")),Peer(Get("P0"))>>
BirthTimes == SeedPeer \o <<Signup,Confirm,A,Clock(2),B,Clock(4),Reject(A1),Renew("B","B1"),Get("B1"),Clock(6),Reject(Renew("B","B2"))>>
Histories == {Scopes,Lifetime,Timing,BirthTimes}
  \cup {Retire(w): w \in {"deleteSubject","deleteClient","deletePool"}}
  \cup {Broken(op,f): op \in {"login","revoke"}, f \in {"cancel","deadline","failed","lost"}}
Initial == [status |-> "absent",sub |-> 1,client |-> 1,pool |-> 1,members |-> {},revoked |-> {},expires |-> [f \in {"A","B","D"} |-> 0]]
Init == /\ trace \in Histories /\ step=1 /\ db=[t \in Teams |-> Initial] /\ clock=0
        /\ issued={} /\ phase="idle" /\ txn=None /\ last=None
Family(q,d) == <<q.family,d.pool,d.client,d.sub>>
Presented(q,d) == IF q.old THEN <<q.family,1,1,1>> ELSE Family(q,d)
Find(q,all) == {x \in all: x.slot=q.slot}
Fresh(q,d,m) == [slot |-> q.slot,team |-> q.team,origin |-> Family(q,d),issuedAt |-> m,
                  deadline |-> m+2,accessKey |-> "access",idKey |-> "id"]
ForAdmin == {"confirm"}
Public == {"signup","login","get","refresh","revoke"}
Live(q,d) == d.status="confirmed" /\ q.client="C" /\ q.digestTeam=q.team /\ Presented(q,d) \in d.members
ValidTicket(q,t) == q.key=(IF q.use="id" THEN t.idKey ELSE t.accessKey) /\ q.use \in {"access","id"}
Online(q,d,t,m) ==
   /\ q.team=t.team /\ q.use="access" /\ q.scope /\ d.status="confirmed"
   /\ t.origin \in d.members /\ t.origin \notin d.revoked
Outcome(q,d,all,m) ==
  IF q.op \in Public \cup ForAdmin /\ q.team#q.perimeter THEN "denied" ELSE
  IF q.op \in Public /\ q.signed THEN "denied" ELSE
  IF q.op \in ForAdmin /\ (~q.signed \/ ~q.right) THEN "denied" ELSE
  CASE q.op="signup" -> IF d.status="absent" /\ q.client="C" THEN "ok" ELSE "denied"
    [] q.op="confirm" -> IF d.status="pending" THEN "ok" ELSE "denied"
    [] q.op="login" -> IF d.status="confirmed" /\ q.pass /\ q.client="C" THEN "ok" ELSE "denied"
    [] q.op="refresh" -> IF Live(q,d) /\ Presented(q,d) \notin d.revoked /\ m<d.expires[q.family] THEN "ok" ELSE "denied"
    [] q.op="revoke" -> IF Live(q,d) THEN "ok" ELSE "denied"
    [] q.op \in {"get","offline"} ->
        IF \E t \in Find(q,all): ValidTicket(q,t) /\ m<t.deadline /\ (q.op="offline" \/ Online(q,d,t,m))
        THEN "ok" ELSE "denied"
    [] OTHER -> "ok"
Apply(q,d,m) ==
  CASE q.op="signup" -> [d EXCEPT !.status="pending"]
    [] q.op="confirm" -> [d EXCEPT !.status="confirmed"]
    [] q.op="login" -> [d EXCEPT !.members=@ \cup {Family(q,d)},!.expires[q.family]=m+4]
    [] q.op="revoke" -> [d EXCEPT !.revoked=@ \cup {Presented(q,d)}]
    [] q.op="deleteSubject" -> [d EXCEPT !.status="retired",!.sub=@+1,!.members={},!.revoked={}]
    [] q.op="deleteClient" -> [d EXCEPT !.status="retired",!.client=@+1,!.members={},!.revoked={}]
    [] q.op="deletePool" -> [d EXCEPT !.status="retired",!.pool=@+1,!.members={},!.revoked={}]
    [] q.op="recreate" -> [d EXCEPT !.status="confirmed"]
    [] OTHER -> d
Stage ==
 /\ phase="idle" /\ step<=Len(trace)
 /\ LET q == trace[step]
        state == db[q.team]
        status == Outcome(q,state,issued,clock)
        changed == IF status="ok" THEN [db EXCEPT ![q.team]=Apply(q,state,clock)] ELSE db
    IN txn'=[q |-> q,prior |-> db,next |-> changed,status |-> status]
 /\ phase'="staged" /\ UNCHANGED <<trace,step,db,clock,issued,last>>
Finish ==
 /\ phase="staged"
 /\ LET q == txn.q
        status == IF txn.status="ok" THEN q.fault ELSE txn.status
        durable == status \in {"ok","lost"}
        issue == status="ok" /\ q.op \in {"login","refresh"}
        ticket == IF issue THEN Fresh(q,txn.next[q.team],clock) ELSE None
    IN /\ db'=IF durable THEN txn.next ELSE txn.prior
       /\ issued'=IF issue THEN issued \cup {ticket} ELSE issued
       /\ clock'=IF status="ok" /\ q.op="time" THEN q.at ELSE clock
       /\ last'=[q |-> q,status |-> status,before |-> txn.prior,priorTickets |-> issued,issued |-> ticket]
 /\ phase'="idle" /\ step'=step+1 /\ txn'=None /\ UNCHANGED trace
Next == Stage \/ Finish
Reply == IF last=None THEN TRUE ELSE last.status=last.q.expect
Publication == IF last=None THEN TRUE ELSE
  /\ (last.issued#None)=(last.status="ok" /\ last.q.op \in {"login","refresh"})
  /\ (last.issued=None => issued=last.priorTickets)
  /\ (last.issued#None => /\ last.issued.accessKey#last.issued.idKey
                          /\ last.issued.origin[1]=last.q.family
                          /\ last.issued.deadline=last.issued.issuedAt+2)
Frame == IF last=None THEN TRUE ELSE
  /\ (last.status \notin {"ok","lost"} => db=last.before)
  /\ (last.q.op \in {"get","offline","refresh","restart","time"} => db=last.before)
  /\ (\A p \in Teams \ {last.q.team} : db[p]=last.before[p])
Abort == phase="staged" => db=txn.prior
Commit == IF last=None THEN TRUE ELSE
 LET q == last.q
 IN last.status \in {"ok","lost"} /\ q.op="login" =>
      /\ db[q.team].expires[q.family]=clock+4
      /\ Family(q,db[q.team]) \in db[q.team].members
      /\ (db[q.team].members \ last.before[q.team].members)={Family(q,db[q.team])}
=============================================================================
