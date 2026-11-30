--------------------- MODULE CognitoPoolGroupLifecycle ---------------------
EXTENDS Naturals, FiniteSets, Sequences

\* Native User Pool group metadata only. An individual physical parent represents
\* its (private database, account, region, pool ID); H and N are successive IDs
\* for the same display name. S is another pool in the owner's DB, P a peer DB.
\* Two groups per pool stand for the 10,000 native limit. Ordinal timestamps
\* and cursor fields abstract actual clocks, JSON, HMAC and SQLite transactions.
\* The histories below constrain whole transactions and their observable replies.
VARIABLES path, pos, state, phase, pending, last

Parents == {"H", "N", "S", "P"}
Names == 1..3
Keys == Parents \X Names
CONSTANT Empty
Row(d,p,c,m) == [description |-> d, precedence |-> p, created |-> c, modified |-> m]
BaseRow == Row(Empty,Empty,1,1)
PeerRow == Row("peer",1,1,1)
OtherRow == Row("other",0,1,1)
InitialRows == [k \in Keys |-> CASE k = <<"P",1>> -> PeerRow
                                    [] k = <<"S",1>> -> OtherRow
                                    [] OTHER -> Empty]
Initial == [rows |-> InitialRows, live |-> {"H","S","P"}, epoch |-> 1]

\* A request's expected status, readback, page and continuation are independent
\* acceptance data. Only the harness uses them, never the service transition.
Command(op,p,n,result) ==
  [op |-> op, pool |-> p, name |-> n, actor |-> "operator",
   grant |-> p, right |-> op, precedence |-> Empty, description |-> Empty,
   tick |-> 1, limit |-> 1, resume |-> FALSE, fault |-> "ok",
   result |-> result, view |-> Empty, page |-> <<>>, more |-> FALSE]
Create(p,n) == [Command("create",p,n,"ok") EXCEPT !.view = BaseRow]
Get(p,n,row) == [Command("get",p,n,IF row=Empty THEN "missing" ELSE "ok") EXCEPT !.view=row]
Delete(p,n) == Command("delete",p,n,"ok")
List(p,lim,res,page,more) ==
  [Command("list",p,1,"ok") EXCEPT !.limit=lim, !.resume=res, !.page=page, !.more=more]
Fail(q,result) == [q EXCEPT !.result=result, !.view=Empty, !.page= <<>>, !.more=FALSE]
Deny(q) == [Fail(q,"denied") EXCEPT !.grant=IF q.pool="P" THEN "S" ELSE "P"]
Write(op,n,d,p) == [Command(op,"H",n,"ok") EXCEPT !.description=d, !.precedence=p, !.tick=2]

EmptyField == Row("",0,1,2)
Replaced == Row("updated",0,1,3)
Update == [Write("update",1,"",0) EXCEPT !.view=EmptyField]
Replace == [Update EXCEPT !.description="updated", !.precedence=Empty, !.tick=3, !.view=Replaced]
First == List("H",1,FALSE,<<1>>,TRUE)
Second == List("H",1,TRUE,<<2>>,FALSE)
Peers == <<Get("S",1,OtherRow), Get("P",1,PeerRow)>>
Two == <<Create("H",1),Create("H",2)>>
Quota == Two \o <<Fail(Create("H",3),"quota"),Create("S",2),Delete("H",1),Create("H",3)>> \o Peers
Lifecycle == <<Create("H",1),Fail(Create("H",1),"duplicate"),Get("H",1,BaseRow),
               Update,Get("H",1,EmptyField),Replace,Get("H",1,Replaced),
               Delete("H",1),Get("H",1,Empty),Fail(Delete("H",1),"missing"),
               Fail(Update,"missing")>> \o Peers
Paging == Two \o <<List("H",0,FALSE,<<>>,FALSE),First,Second,Delete("H",2),
                  Create("H",3),List("H",1,TRUE,<<3>>,FALSE),
                  List("H",2,FALSE,<<1,3>>,FALSE),Delete("H",1),
                  List("H",1,TRUE,<<3>>,FALSE)>> \o Peers
Reopen == Command("restart","H",1,"ok")
ParentLife == Two \o <<First,Command("drop","H",1,"ok"),Command("new","N",1,"ok"),
  Fail(Create("H",3),"missingPool"),Fail(Get("H",1,BaseRow),"missingPool"),Get("N",1,Empty),
  Fail(List("N",1,TRUE,<<>>,FALSE),"cursor"),Create("N",1),Get("N",1,BaseRow)>> \o Peers
RestartHistory == Two \o <<First,Reopen,Fail(Second,"cursor"),Get("H",1,BaseRow),First,Second>> \o Peers
BadRequests ==
  {Deny(Second), [Fail(Second,"denied") EXCEPT !.right="get"],
   [Fail(Second,"cursor") EXCEPT !.pool="P",!.grant="P"],
   [Fail(Second,"cursor") EXCEPT !.pool="S",!.grant="S"],
   [Fail(Second,"cursor") EXCEPT !.actor="reader"],[Fail(Second,"cursor") EXCEPT !.limit=2],
   [Fail(Second,"cursor") EXCEPT !.limit=0]}
Denials ==
  {Deny(Create("H",3)),Deny(Get("H",1,BaseRow)),Deny(Get("H",3,Empty)),
   Deny(Update),Deny(Delete("H",1)),Deny(List("H",0,FALSE,<<>>,FALSE))}
Trouble(q,outcome) == [Fail(q,outcome) EXCEPT !.fault=outcome]
FaultHistory(q,f) ==
  LET before == IF q.op="create" THEN <<>> ELSE <<Create("H",1)>>
      original == IF q.op="create" THEN Empty ELSE BaseRow
      committed == CASE q.op="create" -> BaseRow [] q.op="update" -> EmptyField [] OTHER -> Empty
      after == IF f="lost" THEN committed ELSE original
      retry == IF q.op="create" /\ f="lost" THEN Fail(q,"duplicate")
               ELSE IF q.op="delete" /\ f="lost" THEN Fail(q,"missing") ELSE q
  IN before \o <<Trouble(q,f),Get("H",1,after),retry>> \o Peers
Histories ==
  {Lifecycle,Quota,Paging,ParentLife,RestartHistory}
  \cup {Two \o <<First,q,Second>> \o Peers : q \in BadRequests}
  \cup {Two \o <<q,Get("H",1,BaseRow)>> \o Peers : q \in Denials}
  \cup {FaultHistory(q,f) : q \in {Create("H",1),Update,Delete("H",1)},
                            f \in {"cancel","deadline","failed","lost"}}

Init == /\ path \in Histories /\ pos=1 /\ state=Initial
        /\ phase="ready" /\ pending=Empty /\ last=Empty
IsGroup(q) == q.op \in {"create","get","update","delete","list"}
Authorized(q) == q.grant=q.pool /\ q.right=q.op
Cursor(q,epoch,after) == [pool |-> q.pool, actor |-> q.actor, limit |-> q.limit,
                          epoch |-> epoch, after |-> after]
CursorFits(q,s,c) ==
  IF ~q.resume THEN TRUE ELSE IF c=Empty THEN FALSE ELSE
    /\ c.pool=q.pool /\ c.actor=q.actor /\ c.limit=q.limit /\ c.epoch=s.epoch
Count(rows,p) == Cardinality({n \in Names : rows[<<p,n>>] # Empty})
Status(q,s,c) ==
  IF ~IsGroup(q) THEN "ok" ELSE
  IF ~Authorized(q) THEN "denied" ELSE
  IF q.pool \notin s.live THEN "missingPool" ELSE
  IF q.op="list" THEN IF CursorFits(q,s,c) THEN "ok" ELSE "cursor"
  ELSE LET row == s.rows[<<q.pool,q.name>>] IN
    IF q.op="create" /\ row#Empty THEN "duplicate"
    ELSE IF q.op="create" /\ Count(s.rows,q.pool)>=2 THEN "quota"
    ELSE IF q.op#"create" /\ row=Empty THEN "missing" ELSE "ok"
Patched(q,old) ==
  Row(IF q.description=Empty THEN old.description ELSE q.description,
      IF q.precedence=Empty THEN old.precedence ELSE q.precedence,
      old.created,q.tick)
Propose(q,s) ==
  LET k == <<q.pool,q.name>> IN
  CASE q.op="create" -> [s EXCEPT !.rows[k] = Row(q.description,q.precedence,q.tick,q.tick)]
    [] q.op="update" -> [s EXCEPT !.rows[k] = Patched(q,@)]
    [] q.op="delete" -> [s EXCEPT !.rows[k] = Empty]
    [] q.op="drop" -> [s EXCEPT !.rows = [j \in Keys |-> IF j[1]=q.pool THEN Empty ELSE s.rows[j]],
                                !.live = @ \ {q.pool}]
    [] q.op="new" -> [s EXCEPT !.live = @ \cup {q.pool}]
    [] q.op="restart" -> [s EXCEPT !.epoch = @+1]
    [] OTHER -> s
Ordered(rows,p,a) == SelectSeq(<<1,2,3>>, LAMBDA n : n>a /\ rows[<<p,n>>]#Empty)
Page(q,s,c) ==
  LET after == IF q.resume THEN c.after ELSE 0
      ordered == Ordered(s.rows,q.pool,after)
      take == IF Len(ordered)<q.limit THEN Len(ordered) ELSE q.limit
      next == IF take>0 /\ take<Len(ordered) THEN Cursor(q,s.epoch,ordered[take]) ELSE Empty
  IN [names |-> SubSeq(ordered,1,take), next |-> next]

Start ==
  /\ phase="ready" /\ pos<=Len(path)
  /\ LET q == path[pos]
         c == IF last=Empty THEN Empty ELSE last.saved
         status == Status(q,state,c)
     IN pending'=[q |-> q, prior |-> state, status |-> status, cursor |-> c,
                  staged |-> IF status="ok" THEN Propose(q,state) ELSE state]
  /\ phase'="pending" /\ UNCHANGED <<path,pos,state,last>>
Finish ==
  /\ phase="pending"
  /\ LET q == pending.q
         status == IF pending.status="ok" THEN q.fault ELSE pending.status
         publish == status \in {"ok","lost"}
         s == IF publish THEN pending.staged ELSE pending.prior
         parts == IF q.op="list" /\ status="ok" THEN Page(q,s,pending.cursor)
                  ELSE [names |-> <<>>, next |-> Empty]
         view == IF q.op \in {"create","update","get"} /\ status="ok"
                 THEN s.rows[<<q.pool,q.name>>] ELSE Empty
     IN /\ state'=s
        /\ last'=[q |-> q, prior |-> pending.prior, status |-> status, view |-> view,
                  page |-> parts.names, next |-> parts.next,
                  saved |-> IF parts.next#Empty THEN parts.next ELSE pending.cursor]
  /\ pos'=pos+1 /\ phase'="ready" /\ pending'=Empty /\ UNCHANGED path
Next == Start \/ Finish

ExpectedReply == IF last=Empty THEN TRUE ELSE last.status=last.q.result
ExpectedValue == IF last=Empty THEN TRUE ELSE last.view=last.q.view
ExpectedPage == IF last=Empty THEN TRUE ELSE
  /\ last.page=last.q.page /\ (last.next#Empty)=last.q.more
Frame == IF last=Empty THEN TRUE ELSE
  LET q == last.q
      p == last.prior
      durable == last.status \in {"ok","lost"}
  IN /\ (~durable => state=p)
     /\ (q.op \in {"get","list"} => state=p)
     /\ (IsGroup(q) => /\ state.live=p.live /\ state.epoch=p.epoch
                       /\ \A k \in Keys \ {<<q.pool,q.name>>} : state.rows[k]=p.rows[k])
     /\ (q.op="restart" => state.rows=p.rows /\ state.live=p.live /\ state.epoch=p.epoch+1)
     /\ (q.op="drop" => /\ q.pool \notin state.live
                         /\ \A k \in Keys : state.rows[k]=(IF k[1]=q.pool THEN Empty ELSE p.rows[k]))
InFlight == phase="pending" => state=pending.prior
===============================================================================
