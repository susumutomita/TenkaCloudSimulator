----------------------- MODULE CognitoDirectoryMembership -----------------------
EXTENDS Naturals, FiniteSets, Sequences
CONSTANT None
VARIABLES trace, step, db, phase, txn, last
\* Current user and group incarnations are positive ordinal labels. Separate pools
\* H and S share an owner DB; P represents an independent, populated team DB.
\* Profiles, passwords, timestamps, SQL, IAM evaluation and rendering are native.
Pools == {"H","S","P"}
Users == 1..2
Groups == 1..3
Edge(p,u,ug,g,gg) == <<p,u,ug,g,gg>>
Initial == [users |-> [k \in Pools \X Users |-> 1], groups |-> [k \in Pools \X Groups |-> 1],
            edges |-> {Edge("P",1,1,2,1),Edge("S",2,1,1,1)}, reserved |-> {<<p,u,1>> : p \in Pools,u \in Users}, epoch |-> 1]
Q(op,u,g,expect) ==
  [op |-> op,p |-> "H",u |-> u,g |-> g,grant |-> "H",right |-> op,explicitDeny |-> FALSE,actor |-> "member",
   limit |-> 2,resume |-> FALSE,subject |-> 0,literalOwner |-> u,literalSub |-> 0,fault |-> "ok",expect |-> expect,
   value |-> 0,page |-> <<>>,more |-> FALSE]
Write(op,u,g) == Q(op,u,g,"ok")
Get(u,ver) == [Q("get",u,1,IF ver=0 THEN "missingUser" ELSE "ok") EXCEPT !.value=ver]
Rejection(q,status) == [q EXCEPT !.expect=status,!.value=0,!.page= <<>>,!.more=FALSE]
List(op,u,g,seq) == [Q(op,u,g,"ok") EXCEPT !.page=seq]
Page1(q,seq,more) == [q EXCEPT !.limit=1,!.page=seq,!.more=more]
Resume(q,seq) == [q EXCEPT !.limit=1,!.resume=TRUE,!.page=seq]
Add(u,g) == Write("add",u,g)
Remove(u,g) == Write("remove",u,g)
Del(u) == Write("delete",u,1)
New(u) == [Write("create",u,1) EXCEPT !.value=2]
ByUser(u,seq) == List("byUser",u,1,seq)
ByGroup(g,seq) == List("byGroup",1,g,seq)
PeerReads == <<[ByUser(1,<<2>>) EXCEPT !.p="P",!.grant="P"],
               [ByUser(2,<<1>>) EXCEPT !.p="S",!.grant="S"]>>
Populated == <<Add(1,1),Add(1,2),Add(2,1)>>
Quota == Populated \o <<Add(1,1),Rejection(Add(1,3),"quota"),ByUser(1,<<1,2>>),
       ByGroup(3,<<>>),Remove(1,2),Remove(1,2),Add(1,3),ByUser(1,<<1,3>>),ByGroup(1,<<1,2>>)>> \o PeerReads
UserLifetime == Populated \o <<Rejection(New(1),"duplicate"),Get(1,1),Del(1),Get(1,0),
       Rejection(ByUser(1,<<>>),"missingUser"),ByGroup(1,<<2>>),
       [Rejection(New(1),"duplicate") EXCEPT !.literalSub=1],New(1),Get(1,2),
       [Rejection(Get(1,1),"missingUser") EXCEPT !.subject=1],
       ByUser(1,<<>>),ByGroup(2,<<>>),Add(1,3),ByUser(2,<<1>>)>> \o PeerReads
GroupLifetime == Populated \o <<Write("dropGroup",1,1),Rejection(ByGroup(1,<<>>),"missingGroup"),
        Rejection(Add(1,1),"missingGroup"),ByUser(1,<<2>>),Get(2,1),Write("newGroup",1,1),
        ByGroup(1,<<>>),ByUser(2,<<>>),Add(2,1),ByGroup(1,<<2>>)>> \o PeerReads
Reading == {"byUser","byGroup"}
ScopedRead(op) == IF op="byUser" THEN ByUser(1,<<1,2>>) ELSE ByGroup(1,<<1,2>>)
Deny(q) == [Rejection(q,"denied") EXCEPT !.grant=IF q.p="S" THEN "H" ELSE "S"]
PageScope(op) ==
  LET q == ScopedRead(op)
      next == Resume(q,<<2>>)
      foreign == [Rejection(next,"cursor") EXCEPT !.p="S",!.grant="S"]
      changed == [Rejection(next,"cursor") EXCEPT !.actor="different"]
      selector == IF op="byUser" THEN [Rejection(next,"cursor") EXCEPT !.u=2]
                  ELSE [Rejection(next,"cursor") EXCEPT !.g=2]
      otherOp == IF op="byUser" THEN "byGroup" ELSE "byUser"
  IN Populated \o <<Page1(q,<<1>>,TRUE),Deny(next),foreign,changed,selector,
        [Rejection(next,"cursor") EXCEPT !.op=otherOp,!.right=otherOp],
        [Rejection(next,"cursor") EXCEPT !.limit=2],next,
        Write("restart",1,1),Rejection(next,"cursor"),q,[q EXCEPT !.limit=0,!.page= <<>>]>> \o PeerReads
RecreatedCursor(op) ==
  LET q == ScopedRead(op)
      recreate == IF op="byUser" THEN <<Del(1),New(1)>> ELSE <<Write("dropGroup",1,1),Write("newGroup",1,1)>>
  IN Populated \o <<Page1(q,<<1>>,TRUE)>> \o recreate \o <<Rejection(Resume(q,<<>>),"cursor")>> \o PeerReads
Fault(q,f) == [Rejection(q,f) EXCEPT !.fault=f]
FaultCase(op,f) ==
  LET before == CASE op="create" -> <<Del(1)>> [] op="remove" -> <<Add(1,1)>> [] op="delete" -> <<Add(1,2)>> [] OTHER -> <<>>
      q == CASE op="create" -> New(1) [] op="remove" -> Remove(1,1) [] op="delete" -> Del(1) [] OTHER -> Add(1,1)
      lost == f="lost"
      read == CASE op="create" -> Get(1,IF lost THEN 2 ELSE 0)
                [] op="delete" -> Get(1,IF lost THEN 0 ELSE 1)
                [] op="remove" -> ByGroup(1,IF lost THEN <<>> ELSE <<1>>)
                [] OTHER -> ByUser(1,IF lost THEN <<1>> ELSE <<>>)
      retry == IF lost /\ op="create" THEN Rejection(q,"duplicate") ELSE IF lost /\ op="delete" THEN Rejection(q,"missingUser") ELSE q
  IN before \o <<Fault(q,f),read,retry>> \o PeerReads
Commands == {New(1),Get(1,1),Del(1),Add(1,2),Remove(1,1),ScopedRead("byUser"),ScopedRead("byGroup")}
LiteralSubject == <<Del(1),New(1),Del(1),Del(2),
    [Rejection(New(2),"duplicate") EXCEPT !.literalOwner=1,!.literalSub=2],
    Get(2,0),[New(2) EXCEPT !.literalOwner=1,!.literalSub=3],Get(2,2)>> \o PeerReads
WildcardPolicy == Populated \o <<[Get(1,1) EXCEPT !.grant="*"],
    [ByUser(1,<<1,2>>) EXCEPT !.grant="*"],
    [Rejection(Remove(1,1),"denied") EXCEPT !.grant="*",!.explicitDeny=TRUE],
    [Rejection(Remove(1,1),"denied") EXCEPT !.right="get"],
    [Remove(1,1) EXCEPT !.grant="*"],ByUser(1,<<2>>)>> \o PeerReads
Histories == {Quota,UserLifetime,GroupLifetime,LiteralSubject,WildcardPolicy}
  \cup {PageScope(op) : op \in Reading} \cup {RecreatedCursor(op) : op \in Reading}
  \cup {Populated \o <<Deny(q),Get(1,1)>> \o PeerReads : q \in Commands}
  \cup {<<Del(1),Deny(Get(1,0)),Deny(Add(1,1)),Get(1,0)>> \o PeerReads}
  \cup {FaultCase(op,f) : op \in {"create","delete","add","remove"},f \in {"failed","cancel","deadline","lost"}}

Init == /\ trace \in Histories /\ step=1 /\ db=Initial /\ phase="idle" /\ txn=None /\ last=None
UsersAt(d,q) == d.users[<<q.p,q.u>>]
GroupsAt(d,q) == d.groups[<<q.p,q.g>>]
CurrentEdge(d,q) == Edge(q.p,q.u,UsersAt(d,q),q.g,GroupsAt(d,q))
Owned(d,q) == {e \in d.edges : e[1]=q.p /\ e[2]=q.u /\ e[3]=UsersAt(d,q)}
Internal(q) == q.op \in {"dropGroup","newGroup","restart"}
Cursor(q,d,after) == [pool |-> q.p,actor |-> q.actor,op |-> q.op,kindKey |-> IF q.op="byUser" THEN q.u ELSE q.g,
   incarnation |-> IF q.op="byUser" THEN UsersAt(d,q) ELSE GroupsAt(d,q), limit |-> q.limit, epoch |-> d.epoch, after |-> after]
ValidToken(q,d,c) == IF ~q.resume THEN TRUE ELSE IF c=None THEN FALSE ELSE c=Cursor(q,d,c.after)
Outcome(q,d,c) ==
  IF Internal(q) THEN "ok" ELSE
  IF q.grant \notin {q.p,"*"} \/ q.right#q.op \/ q.explicitDeny THEN "denied" ELSE
  IF q.op="create" THEN IF UsersAt(d,q)>0 \/ <<q.p,q.literalOwner,q.literalSub>> \in d.reserved THEN "duplicate" ELSE "ok"
  ELSE IF q.op#"byGroup" /\ (UsersAt(d,q)=0 \/ (q.subject>0 /\ q.subject#UsersAt(d,q))) THEN "missingUser"
  ELSE IF q.op \in {"add","remove","byGroup"} /\ GroupsAt(d,q)=0 THEN "missingGroup"
  ELSE IF q.op="add" /\ CurrentEdge(d,q) \notin d.edges /\ Cardinality(Owned(d,q))>=2 THEN "quota"
  ELSE IF q.op \in Reading /\ ~ValidToken(q,d,c) THEN "cursor"
  ELSE "ok"
Apply(q,d) ==
  CASE q.op="add" -> [d EXCEPT !.edges=@ \cup {CurrentEdge(d,q)}]
    [] q.op="remove" -> [d EXCEPT !.edges=@ \ {CurrentEdge(d,q)}]
    [] q.op="create" -> [d EXCEPT !.users[<<q.p,q.u>>]=2,!.reserved=@ \cup {<<q.p,q.u,2>>}]
    [] q.op="delete" -> [d EXCEPT !.users[<<q.p,q.u>>]=0,!.edges=@ \ Owned(d,q)]
    [] q.op="dropGroup" -> [d EXCEPT !.groups[<<q.p,q.g>>]=0,
                 !.edges={e \in @ : e[1]#q.p \/ e[4]#q.g \/ e[5]#GroupsAt(d,q)}]
    [] q.op="newGroup" -> [d EXCEPT !.groups[<<q.p,q.g>>]=2]
    [] q.op="restart" -> [d EXCEPT !.epoch=@+1]
    [] OTHER -> d
ReadPage(q,d,c) ==
  LET eligible == IF q.op="byUser" THEN {e[4] : e \in Owned(d,q)}
                  ELSE {e[2] : e \in {m \in d.edges : m[1]=q.p /\ m[4]=q.g /\ m[5]=GroupsAt(d,q)}}
      after == IF q.resume THEN c.after ELSE 0
      ordered == SelectSeq(<<1,2,3>>,LAMBDA n : n \in eligible /\ n>after)
      take == IF Len(ordered)<q.limit THEN Len(ordered) ELSE q.limit
  IN [page |-> SubSeq(ordered,1,take),next |-> IF take>0 /\ take<Len(ordered) THEN Cursor(q,d,ordered[take]) ELSE None]
Stage ==
  /\ phase="idle" /\ step<=Len(trace)
  /\ LET q == trace[step]
         c == IF last=None THEN None ELSE last.saved
         status == Outcome(q,db,c)
     IN txn'=[q |-> q,prior |-> db,staged |-> IF status="ok" THEN Apply(q,db) ELSE db,status |-> status,c |-> c]
  /\ phase'="staged" /\ UNCHANGED <<trace,step,db,last>>
Finish ==
  /\ phase="staged"
  /\ LET q == txn.q
         status == IF txn.status="ok" THEN q.fault ELSE txn.status
         durable == status \in {"ok","lost"}
         out == IF durable THEN txn.staged ELSE txn.prior
         read == IF status="ok" /\ q.op \in Reading THEN ReadPage(q,out,txn.c) ELSE [page |-> <<>>,next |-> None]
         value == IF status="ok" /\ q.op \in {"create","get"} THEN UsersAt(out,q) ELSE 0
     IN /\ db'=out /\ last'=[q |-> q,status |-> status,value |-> value,page |-> read.page,next |-> read.next,
                           saved |-> IF read.next=None THEN txn.c ELSE read.next,prior |-> txn.prior]
  /\ step'=step+1 /\ phase'="idle" /\ txn'=None /\ UNCHANGED trace
Next == Stage \/ Finish
Reply == IF last=None THEN TRUE ELSE last.status=last.q.expect /\ last.value=last.q.value
ReadViews == IF last=None THEN TRUE ELSE last.page=last.q.page /\ (last.next#None)=last.q.more
NoOrphan == \A e \in db.edges :
  /\ e[3]>0 /\ e[5]>0 /\ e[3]=db.users[<<e[1],e[2]>>] /\ e[5]=db.groups[<<e[1],e[4]>>]
Frame == IF last=None THEN TRUE ELSE
  LET p == last.prior
  IN /\ (last.status \notin {"ok","lost"} => db=p)
     /\ (last.q.op \in Reading \cup {"get"} => db=p)
     /\ (last.q.op="restart" => db.edges=p.edges /\ db.users=p.users /\ db.groups=p.groups /\ db.epoch=p.epoch+1)
     /\ \A pool \in Pools \ {last.q.p} :
           /\ {e \in db.edges:e[1]=pool}={e \in p.edges:e[1]=pool}
           /\ \A u \in Users:db.users[<<pool,u>>]=p.users[<<pool,u>>]
           /\ \A g \in Groups:db.groups[<<pool,g>>]=p.groups[<<pool,g>>]
ReservedSubjects == /\ (IF last=None THEN TRUE ELSE last.prior.reserved \subseteq db.reserved)
                    /\ \A p \in Pools,u \in Users : db.users[<<p,u>>]=0 \/ <<p,u,db.users[<<p,u>>]>> \in db.reserved
InFlight == phase="staged" => db=txn.prior
=============================================================================
