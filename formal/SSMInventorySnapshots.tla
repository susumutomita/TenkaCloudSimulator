-------------------------- MODULE SSMInventorySnapshots --------------------------
EXTENDS Naturals, Sequences, FiniteSets, TLC

Primary == <<"A","east","i">>
Sibling == <<"A","east","j">>
Peer == <<"B","east","i">>
West == <<"A","west","i">>
Sites == {Primary,Sibling,Peer,West}
Kinds == {"App","Other","New"}
Keys == Sites \X Kinds
K(s,k) == <<s,k>>
Owner == K(Primary,"App")
SiblingKey == K(Sibling,"App")
PeerKey == K(Peer,"App")
OtherKey == K(Primary,"Other")
Bucket(s) == {x \in Sites : x[1]=s[1] /\ x[2]=s[2]}

Item(attrs,at,entries) == [attrs |-> attrs, at |-> at, entries |-> entries]
Old == Item("Name",1,<<"old","dup","dup">>)
New == Item("Name",2,<<"new","dup","dup">>)
Later == Item("Name",2,Old.entries)
Foreign == Item("name",3,<<"different","different">>)
Empty == Item("",0,<<>>)
Row(gen,epoch,body) == [gen |-> gen, epoch |-> epoch, body |-> body]
None == Row(0,0,Empty)
EmptyDB == [k \in Keys |-> None]
Seed == [EmptyDB EXCEPT ![Owner]=Row(1,1,Old),
                        ![SiblingKey]=Row(1,2,Item("Name",1,<<"sib1","sib2","sib3">>)),
                        ![PeerKey]=Row(1,3,Item("Name",1,<<"peer1","peer2","peer3">>)),
                        ![K(West,"App")]=Row(1,4,Item("name",1,<<"west1","west2","west3">>)),
                        ![OtherKey]=Row(1,5,Item("Port",1,<<"443","80","53">>))]
Replace(db,key,row) == [db EXCEPT ![key]=row]
RemoveNode(db,s) == [k \in Keys |-> IF k[1]=s THEN None ELSE db[k]]
Names(db,s) == {k \in Kinds : \E n \in Bucket(s): db[K(n,k)]#None}
Mismatch(db,s,k,attrs) == \E n \in Bucket(s): db[K(n,k)]#None /\ db[K(n,k)].body.attrs#attrs

Op(cmd,s,k,body,person,right,limit,using) ==
  [cmd |-> cmd,site |-> s,key |-> K(s,k),body |-> body,person |-> person,
   right |-> right,limit |-> limit,using |-> using]
PutAt(s,k,body) == Op("put",s,k,body,"role","put*",1,FALSE)
Look(s,k,lim,using) == Op("list",s,k,Empty,"role","list*",lim,using)
Plain(cmd) == Op(cmd,Primary,"App",Empty,"role","",1,FALSE)
Named(op,id) == [op EXCEPT !.person=id]
Right(op,grant) == [op EXCEPT !.right=grant]
Stage == Plain("stage")
Commit == Plain("commit")
Lost == Plain("lost")
Stop == Plain("cancel")
Deadline == Plain("deadline")
Fault == Plain("fault")
Withdraw(s) == [Plain("withdraw") EXCEPT !.site=s]
Acquire(s) == [Plain("acquire") EXCEPT !.site=s]
Restart == Plain("restart")
BadBatch == Plain("badBatch")
Tamper == Plain("tamper")
PrimaryPut == PutAt(Primary,"App",New)
First == Look(Primary,"App",1,FALSE)
More == Look(Primary,"App",1,TRUE)
Prg(id,steps) == [id |-> id,steps |-> steps]
Write(op) == <<op,Stage,Commit>>
Drop(s,k) == Write(PutAt(s,k,Empty))
NewKey == K(Primary,"New")
Fresh == PutAt(Primary,"New",Foreign)
MakeSpace == Drop(Primary,"Other")

CFNBegin == <<Plain("cfnSeal"),Plain("cfnStage")>>
CFNDone == CFNBegin \o <<Plain("cfnFinal")>>
CFNAfterFailure == <<Restart,First,Look(Sibling,"App",1,FALSE)>> \o CFNDone

Programs == {
  Prg("cfnCommitted",<<First,Plain("cfnSeal"),First,Plain("cfnStage"),Plain("cfnFinal"),Restart,First,Look(Peer,"App",1,FALSE)>>),
  Prg("cfnVetoed",CFNBegin \o <<Plain("cfnVeto")>> \o CFNAfterFailure),
  Prg("cfnLateRow",CFNBegin \o <<Plain("cfnSurvivor"),Plain("cfnFinal")>> \o CFNAfterFailure),
  Prg("cfnLateJournal",CFNBegin \o <<Plain("cfnJournalDrift"),Plain("cfnFinal")>> \o CFNAfterFailure),
  Prg("cfnReplaced",<<Plain("cfnSeal"),Plain("cfnReplace"),Plain("cfnStage"),First>>),
  Prg("cfnForeignJournal",<<Plain("cfnSeal"),Plain("cfnForeignJournal"),Plain("cfnStage"),Plain("cfnRepairJournal")>> \o CFNDone),
  Prg("cfnWrongStoredFence",<<Plain("cfnSeal"),Plain("cfnStage"),Plain("cfnRepairStored")>> \o CFNDone),
  Prg("cfnEmpty",Drop(Primary,"App") \o Drop(Primary,"Other") \o CFNDone \o <<Look(Sibling,"App",1,FALSE)>>),
  Prg("stagedRuntime",MakeSpace \o <<Fresh,Stage,Plain("stageStop"),Commit,Restart,Fresh,Stage,Commit>>),
  Prg("stagedOwnership",MakeSpace \o <<Fresh,Stage,Plain("stageDisown"),Commit,Restart,Fresh,Stage,Commit>>),
  Prg("threePages",<<First,More,More>>),
  Prg("sizeTwo",<<Look(Primary,"App",2,FALSE),Look(Primary,"App",2,TRUE)>>),
  Prg("sameContent",<<First>> \o Write(PutAt(Primary,"App",Old)) \o <<More>>),
  Prg("changedClock",<<First>> \o Write(PutAt(Primary,"App",Later)) \o <<More>>),
  Prg("replace",<<First>> \o Write(PrimaryPut) \o <<More,First>>),
  Prg("clear",<<First>> \o Drop(Primary,"App") \o <<More,First>>),
  Prg("clearTwice",Drop(Primary,"App") \o Drop(Primary,"App") \o <<First>>),
  Prg("reinstate",<<First>> \o Drop(Primary,"App") \o Write(PutAt(Primary,"App",Old)) \o <<More,First>>),
  Prg("wrongActor",<<First,Named(More,"secondRole")>>),
  Prg("wrongType",<<First,Look(Primary,"Other",1,TRUE)>>),
  Prg("wrongNode",<<First,Look(Sibling,"App",1,TRUE)>>),
  Prg("wrongTeam",<<First,Look(Peer,"App",1,TRUE)>>),
  Prg("wrongRegion",<<First,Look(West,"App",1,TRUE)>>),
  Prg("wrongLimit",<<First,Look(Primary,"App",2,TRUE)>>),
  Prg("reopened",<<First,Restart,More,More>>),
  Prg("deniedThenAllowed",<<First,Right(More,"deny"),More>>),
  Prg("grantArn",<<Right(First,"instanceArn"),Right(PrimaryPut,"instanceArn")>>),
  Prg("revokedBeforeStage",<<PrimaryPut,Plain("revoke"),Stage,Plain("restore"),PrimaryPut,Stage,Commit>>),
  Prg("readFailure",<<First,Plain("readFault"),More>>),
  Prg("staleReadPolicy",<<Plain("openRead"),Plain("revoke"),Plain("finishRead")>>),
  Prg("freshRead",<<Plain("openRead"),Plain("finishRead")>>),
  Prg("duplicatesWritten",Write(PrimaryPut) \o <<First,More,More>>),
  Prg("wrongAction",<<Right(First,"put*"),Right(PrimaryPut,"list*")>>),
  Prg("badIdentity",<<Named(PrimaryPut,"expired"),Named(First,"foreignSigner")>>),
  Prg("deniedAbsent",<<Withdraw(Primary),Right(First,"deny"),Right(PrimaryPut,"deny")>>),
  Prg("tampered",<<First,Tamper,More>>),
  Prg("stalePreflight",<<PrimaryPut,Withdraw(Primary),Acquire(Primary),Stage>>),
  Prg("staleRead",<<Plain("openRead"),Withdraw(Primary),Acquire(Primary),Plain("finishRead")>>),
  Prg("retirement",<<First,Withdraw(Primary),First,Acquire(Primary),First,More>>),
  Prg("newLease",<<First,Withdraw(Primary),Acquire(Primary)>> \o Write(PutAt(Primary,"App",Old)) \o <<More,First>>),
  Prg("retireFault",<<First,Plain("retireFault"),More>>),
  Prg("readAfterLoss",<<PrimaryPut,Stage,Lost,Restart,First>>),
  Prg("cancel",<<First,PrimaryPut,Stage,Stop,More,PrimaryPut,Stage,Commit,First>>),
  Prg("deadline",<<First,PrimaryPut,Stage,Deadline,More,PrimaryPut,Stage,Commit,First>>),
  Prg("fault",<<First,PrimaryPut,Stage,Fault,More>>),
  Prg("newSchemaCancel",MakeSpace \o <<Fresh,Stage,Stop,Fresh,Stage,Commit>>),
  Prg("newSchemaDeadline",MakeSpace \o <<Fresh,Stage,Deadline,Fresh,Stage,Commit>>),
  Prg("newSchemaFault",MakeSpace \o <<Fresh,Stage,Fault,Fresh,Stage,Commit>>),
  Prg("badBatch",MakeSpace \o <<BadBatch,Fresh,Stage,Commit>>),
  Prg("sameTypeConflict",<<PutAt(Primary,"App",Foreign),Stage>>),
  Prg("siblingSchema",Drop(Primary,"App") \o <<PutAt(Primary,"App",Foreign),Stage>>),
  Prg("freeSchema",Drop(Primary,"App") \o Drop(Sibling,"App") \o Write(PutAt(Primary,"App",Foreign))),
  Prg("typeQuota",<<Fresh,Stage>> \o MakeSpace \o Write(Fresh)),
  Prg("peerChange",Write(PutAt(Peer,"App",New)) \o <<First,Look(Peer,"App",1,FALSE)>>),
  Prg("siblingWrites",<<First>> \o Write(PutAt(Sibling,"App",New)) \o <<More>>),
  Prg("cleanup",MakeSpace \o Write(Fresh) \o <<Withdraw(Primary),Restart,Look(Sibling,"App",1,FALSE)>>)
}

T(tokKey,g,epoch,id,lim,pos) == [key |-> tokKey,gen |-> g,epoch |-> epoch,
                                   actor |-> id,limit |-> lim,pos |-> pos]
NoToken == T(Owner,0,0,"",0,0)
Result(code,entries,at,version,tok) ==
  [code |-> code,entries |-> entries,at |-> at,version |-> version,tok |-> tok]
Bare(code) == Result(code,<<>>,0,"",NoToken)
Request(op,g,phase,plan) == [op |-> op,gen |-> g,phase |-> phase,plan |-> plan,ready |-> TRUE,owned |-> TRUE]
Idle == Request(Plain("idle"),0,"idle",None)
\* The CFN path has one addressed stack incarnation. Its guest seal precedes
\* the final SQLite transaction; the held lease record can outlive that seal.
CFNTx(phase,stack,fence,journal,rows,owned,remaining,history) ==
  [phase |-> phase,stack |-> stack,fence |-> fence,journal |-> journal,
   rows |-> rows,owned |-> owned,remaining |-> remaining,history |-> history]
NoCFNTx == CFNTx("idle",0,0,0,EmptyDB,FALSE,0,0)
NoTargetRows(db) == \A k \in Kinds: db[K(Primary,k)]=None
CFNRefuse(v,reason) == [v EXCEPT !.del=NoCFNTx,!.out=Bare(reason)]
SealCFN(v) ==
  [v EXCEPT !.ready[Primary]=FALSE,
     !.del=CFNTx("sealed",v.stack,0,0,EmptyDB,FALSE,0,0),!.out=Bare("sealed")]
StageCFN(v) ==
  LET d==v.del
      populated==~NoTargetRows(v.db)
      matching==\A k \in Kinds:
                 LET row==v.db[K(Primary,k)] IN row=None \/ row.gen=v.gen[Primary]
  IN IF d.stack#v.stack \/ ~v.owned[Primary] THEN CFNRefuse(v,"stack")
     ELSE IF populated /\ (v.journalStack#v.stack \/ v.gen[Primary]=0 \/ ~matching)
          THEN CFNRefuse(v,"journal")
     ELSE [v EXCEPT !.del=CFNTx("staged",v.stack,IF populated THEN v.gen[Primary] ELSE 0,
                     v.gen[Primary],RemoveNode(v.db,Primary),FALSE,0,v.stack),!.out=Bare("stagedDelete")]
FinishCFN(v,cmd) ==
  LET d==v.del IN
  IF ~NoTargetRows(d.rows) THEN CFNRefuse(v,"survivor")
  ELSE IF d.fence#0 /\ d.journal#d.fence THEN CFNRefuse(v,"changedJournal")
  ELSE IF cmd="cfnVeto" THEN CFNRefuse(v,"commitFault")
  ELSE [v EXCEPT !.db=d.rows,!.owned[Primary]=d.owned,!.stack=d.remaining,
                 !.history=d.history,!.del=NoCFNTx,!.out=Bare("deleted")]

Initial == [db |-> Seed,gen |-> [s \in Sites |-> 1],serial |-> 5,ready |-> [s \in Sites |-> TRUE],owned |-> [s \in Sites |-> TRUE],live |-> TRUE,req |-> Idle,
            saved |-> NoToken,out |-> Bare("init"),stack |-> 1,journalStack |-> 1,history |-> 0,del |-> NoCFNTx]
Can(op) == op.person \in {"role","secondRole"}
           /\ IF op.cmd="put" THEN op.right="put*" ELSE op.right="list*"
Guard(v,op) == LET decision==IF ~Can(op) \/ ~v.live THEN "denied"
               ELSE IF v.gen[op.site]=0 THEN "node" ELSE "ok"
               IN IF decision="ok" /\ v.gen[op.site]#0 /\ ~v.ready[op.site] THEN "node" ELSE decision
Open(v,op,phase) ==
  IF Guard(v,op)#"ok" THEN [v EXCEPT !.out=Bare(Guard(v,op))]
  ELSE [v EXCEPT !.req=Request(op,v.gen[op.site],phase,None),!.out=Bare("open")]
Epoch(v,row,body) == IF row#None /\ row.body=body THEN row.epoch ELSE v.serial+1
Proposed(v,p) ==
  IF p.op.body=Empty THEN None
  ELSE Row(p.gen,Epoch(v,v.db[p.op.key],p.op.body),p.op.body)
CanStage(v,r) ==
  IF ~v.live THEN "denied"
  ELSE IF v.gen[r.op.site]=0 \/ v.gen[r.op.site]#r.gen THEN "node"
  ELSE IF r.op.body#Empty /\ Mismatch(v.db,r.op.site,r.op.key[2],r.op.body.attrs) THEN "schema"
  ELSE IF r.op.body#Empty /\ r.op.key[2]\notin Names(v.db,r.op.site)
          /\ Cardinality(Names(v.db,r.op.site))>=2 THEN "capacity"
  ELSE "ok"
Prepare(v) ==
  LET r == v.req
      why == CanStage(v,r)
  IN IF why#"ok" THEN [v EXCEPT !.req=Idle,!.out=Bare(why)]
     ELSE [v EXCEPT !.req=[r EXCEPT !.phase="staged",!.plan=Proposed(v,r)],!.out=Bare("staged")]
Finish(v,cmd) ==
  LET r == v.req
      deliver == IF cmd="lost" THEN "unknown" ELSE "ok"
  IN IF ~r.ready \/ ~r.owned THEN [v EXCEPT !.req=Idle,!.out=Bare("node")]
     ELSE IF cmd \in {"cancel","deadline","fault"}
     THEN [v EXCEPT !.req=Idle,!.out=Bare(cmd)]
     ELSE [v EXCEPT !.db=Replace(v.db,r.op.key,r.plan),!.serial=IF r.plan.epoch>v.serial THEN r.plan.epoch ELSE v.serial,
                    !.req=Idle,!.out=Bare(deliver)]
CheckToken(v,op,row) ==
  LET t == v.saved IN
    /\ row#None /\ t.key=op.key /\ t.gen=v.gen[op.site] /\ t.epoch=row.epoch
    /\ t.actor=op.person /\ t.limit=op.limit /\ t.pos>0 /\ t.pos<Len(row.body.entries)
Page(v,op) ==
  LET row == v.db[op.key]
      start == IF op.using THEN v.saved.pos+1 ELSE 1
      stop == IF start+op.limit-1<Len(row.body.entries) THEN start+op.limit-1 ELSE Len(row.body.entries)
      next == IF stop<Len(row.body.entries)
              THEN T(op.key,v.gen[op.site],row.epoch,op.person,op.limit,stop) ELSE NoToken
  IN IF Guard(v,op)#"ok" THEN [v EXCEPT !.out=Bare(Guard(v,op))]
     ELSE IF op.using /\ ~CheckToken(v,op,row) THEN [v EXCEPT !.out=Bare("token")]
     ELSE IF row=None THEN [v EXCEPT !.out=Bare("page")]
     ELSE [v EXCEPT !.out=Result("page",SubSeq(row.body.entries,start,stop),row.body.at,"1.0",next),
                    !.saved=IF next=NoToken THEN v.saved ELSE next]
Step(v,op) ==
  CASE op.cmd="cfnSeal" -> SealCFN(v)
    [] op.cmd="cfnStage" -> StageCFN(v)
    [] op.cmd\in{"cfnFinal","cfnVeto"} -> FinishCFN(v,op.cmd)
    [] op.cmd="cfnSurvivor" -> [v EXCEPT !.del.rows[OtherKey]=v.db[OtherKey]]
    [] op.cmd="cfnJournalDrift" -> [v EXCEPT !.del.journal=2]
    [] op.cmd="cfnForeignJournal" -> [v EXCEPT !.journalStack=2]
    [] op.cmd="cfnRepairStored" -> [v EXCEPT !.db[Owner].gen=v.gen[Primary]]
    [] op.cmd="cfnRepairJournal" -> [v EXCEPT !.journalStack=1]
    \* One completed competing delete/recreate plus a write to that new stack.
    [] op.cmd="cfnReplace" -> [v EXCEPT !.stack=2,!.journalStack=2,!.gen[Primary]=2,
         !.owned[Primary]=TRUE,!.ready[Primary]=TRUE,!.history=1,!.serial=6,
         !.db=Replace(RemoveNode(v.db,Primary),Owner,Row(2,6,New)),!.out=Bare("replacement")]
    [] op.cmd="put" -> Open(v,op,"admitted")
    [] op.cmd="stage" -> Prepare(v)
    [] op.cmd \in {"commit","lost","cancel","deadline","fault"} -> Finish(v,op.cmd)
    [] op.cmd="list" -> Page(v,op)
    [] op.cmd="revoke" -> [v EXCEPT !.live=FALSE,!.out=Bare("revoked")]
    [] op.cmd="restore" -> [v EXCEPT !.live=TRUE,!.out=Bare("restored")]
    [] op.cmd="badBatch" -> [v EXCEPT !.out=Bare("validation")]
    [] op.cmd="withdraw" -> [v EXCEPT !.gen[op.site]=0,!.ready[op.site]=FALSE,!.owned[op.site]=FALSE,!.db=RemoveNode(v.db,op.site),!.out=Bare("retired")]
    [] op.cmd="acquire" -> [v EXCEPT !.gen[op.site]=2,!.ready[op.site]=TRUE,!.owned[op.site]=TRUE,!.out=Bare("acquired")]
    [] op.cmd="restart" -> [v EXCEPT !.req=Idle,!.out=Bare("restart")]
    [] op.cmd="stageStop" -> [v EXCEPT !.req.ready=FALSE,!.out=Bare("staged")]
    [] op.cmd="stageDisown" -> [v EXCEPT !.req.owned=FALSE,!.out=Bare("staged")]
    [] op.cmd="readFault" -> [v EXCEPT !.out=Bare("fault")]
    [] op.cmd="retireFault" -> [v EXCEPT !.out=Bare("fault")]
    [] op.cmd="tamper" -> [v EXCEPT !.saved.pos=99,!.out=Bare("tamper")]
    [] op.cmd="openRead" -> Open(v,First,"read")
    [] op.cmd="finishRead" ->
         IF v.gen[Primary]#v.req.gen THEN [v EXCEPT !.req=Idle,!.out=Bare("node")]
         ELSE [Page(v,First) EXCEPT !.req=Idle]

VARIABLES program, pc, view, before, last
vars == <<program,pc,view,before,last>>
\* A single explicit initial storage fault: one of two persisted target
\* types still carries an older fence than a different current journal.
InitialFor(p) == IF p.id="cfnWrongStoredFence"
                 THEN [Initial EXCEPT !.gen[Primary]=2,!.db[OtherKey].gen=2]
                 ELSE Initial
Init == /\ program \in Programs /\ pc=0 /\ view=InitialFor(program) /\ before=InitialFor(program) /\ last=Plain("init")
Advance == /\ pc<Len(program.steps) /\ pc'=pc+1 /\ UNCHANGED program
           /\ last'=program.steps[pc+1] /\ before'=view /\ view'=Step(view,last')
Next == Advance \/ (pc=Len(program.steps) /\ UNCHANGED vars)
Spec == Init /\ [][Next]_vars

TypeOK == /\ DOMAIN view.db=Keys /\ DOMAIN view.gen=Sites /\ view.serial \in 5..12
          /\ view.req.phase \in {"idle","admitted","staged","read"}
          /\ \A k \in Keys: view.db[k]=None \/ (view.db[k].epoch>0 /\ (view.db[k].gen=view.gen[k[1]] \/
              (program.id="cfnWrongStoredFence" /\ k=Owner /\ view.db[k].gen=1 /\ view.gen[Primary]=2)) /\ view.gen[k[1]]#0)
NoLeak == last.cmd\in{"put","list"} /\ (~before.live \/ last.person\notin{"role","secondRole"}
          \/ last.right#(IF last.cmd="put" THEN "put*" ELSE "list*")) =>
          view.out=Bare("denied") /\ view.req=before.req /\ view.db=before.db
OwnedNode == /\ (last.cmd\in{"put","list"} /\ Can(last) /\ before.gen[last.site]=0 => view.out=Bare("node"))
             /\ (last.cmd\in{"stage","finishRead"} /\ before.req.gen#before.gen[before.req.op.site]
                 => view.out=Bare("node") /\ view.req=Idle /\ view.db=before.db)
PrivateStage == last.cmd\in{"put","stage","badBatch"} =>
               view.db=before.db /\ view.serial=before.serial
               /\ (last.cmd="badBatch" => view.req=before.req /\ view.out=Bare("validation"))
StagedExact == view.req.phase="staged" =>
  LET r==view.req IN
      /\ r.gen=view.gen[r.op.site]
      /\ (r.op.body=Empty => r.plan=None)
      /\ (r.op.body#Empty => r.plan.body=r.op.body /\ r.plan.gen=r.gen /\ r.plan.epoch>0)
SchemaGate == last.cmd="stage" /\ before.live /\ before.gen[before.req.op.site]=before.req.gen /\ before.req.op.body#Empty =>
  LET p==before.req.op IN
      /\ ((\E n\in Bucket(p.site): before.db[K(n,p.key[2])]#None /\ before.db[K(n,p.key[2])].body.attrs#p.body.attrs) => view.out=Bare("schema") /\ view.req=Idle)
      /\ (p.key[2]\notin Names(before.db,p.site) /\ Cardinality(Names(before.db,p.site))>=2 => view.out=Bare("capacity") /\ view.req=Idle)
StageOutcome == last.cmd="stage" =>
  LET r == before.req
      op == r.op
      keys == {k \in Kinds: \E site \in Bucket(op.site): before.db[K(site,k)]#None}
      newType == op.key[2] \notin keys
      schemaOK == \A n \in Bucket(op.site): LET old==before.db[K(n,op.key[2])] IN old=None \/ old.body.attrs=op.body.attrs
      valid == before.live /\ before.gen[op.site]=r.gen /\ r.gen#0
               /\ (op.body=Empty \/ ((~newType \/ Cardinality(keys)<2) /\ schemaOK))
  IN /\ ((~before.live) => view.out=Bare("denied") /\ view.req=Idle)
     /\ (valid => view.req.phase="staged" /\ view.out=Bare("staged"))
AbortFrame == last.cmd\in{"cancel","deadline","fault"} =>
  before.req.phase="staged" /\ view.db=before.db /\ view.serial=before.serial /\ view.req=Idle /\ view.out=Bare(last.cmd)
CommitSnapshot == last.cmd\in{"commit","lost"} /\ before.req.ready /\ before.req.owned =>
  LET r==before.req
      key==r.op.key
      old==before.db[key]
      got==view.db[key]
  IN /\ r.phase="staged" /\ view.req=Idle /\ got=r.plan
     /\ (r.op.body=Empty => got=None)
     /\ (r.op.body#Empty =>
          /\ got.body=r.op.body /\ got.gen=r.gen
          /\ (old#None /\ old.body=r.op.body => got.epoch=old.epoch)
          /\ ((old=None \/ old.body#r.op.body) => got.epoch>before.serial /\ view.serial=got.epoch))
     /\ \A k\in Keys\{key}: view.db[k]=before.db[k]
Delivery == /\ (last.cmd="lost" => view.out=Bare("unknown"))
            /\ (last.cmd="commit" /\ before.req.ready /\ before.req.owned => view.out=Bare("ok"))
PostWriteFence ==
  /\ (last.cmd\in{"stageStop","stageDisown"} =>
       /\ before.req.phase="staged" /\ before.req.plan#None /\ view.req.plan=before.req.plan
       /\ view.out=Bare("staged") /\ view.db=before.db /\ view.serial=before.serial
       /\ view.owned=before.owned /\ view.ready=before.ready /\ view.gen=before.gen
       /\ view.req.owned=(last.cmd="stageStop") /\ view.req.ready=(last.cmd="stageDisown"))
  /\ (last.cmd="commit" /\ (~before.req.ready \/ ~before.req.owned) =>
       /\ before.req.phase="staged" /\ view.req=Idle /\ view.out=Bare("node")
       /\ view.db=before.db /\ view.gen=before.gen /\ view.serial=before.serial
       /\ view.owned=before.owned /\ view.ready=before.ready)
DurableSchema == \A left,right \in Keys:
    left[1][1]=right[1][1] /\ left[1][2]=right[1][2] /\ left[2]=right[2]
    /\ view.db[left]#None /\ view.db[right]#None =>
    view.db[left].body.attrs=view.db[right].body.attrs
Lifetime == /\ (last.cmd="withdraw" =>
              /\ view.gen[last.site]=0 /\ \A k\in Keys: IF k[1]=last.site THEN view.db[k]=None ELSE view.db[k]=before.db[k])
            /\ (last.cmd="acquire" => view.gen[last.site]=2 /\ view.db=before.db)
            /\ (last.cmd\in{"restart","retireFault"} => view.db=before.db /\ view.serial=before.serial /\ view.gen=before.gen)
CursorOK(t,op,row,g) ==
  /\ row#None /\ t.key=op.key /\ t.gen=g /\ t.epoch=row.epoch /\ t.actor=op.person
  /\ t.limit=op.limit /\ t.pos \in 1..(Len(row.body.entries)-1)
ScopedRead == last.cmd="list" /\ Can(last) /\ before.live /\ before.gen[last.site]#0 /\ before.ready[last.site] =>
  LET r==before.db[last.key]
      ok==~last.using \/ CursorOK(before.saved,last,r,before.gen[last.site])
  IN /\ (ok => view.out.code="page") /\ (~ok => view.out=Bare("token"))
ReadProjection == last.cmd="list" /\ view.out.code="page" =>
  LET r==before.db[last.key]
      lo==IF last.using THEN before.saved.pos+1 ELSE 1
      count==Len(r.body.entries)
      end==IF lo+last.limit<=count THEN lo+last.limit-1 ELSE count
  IN IF r=None THEN view.out=Bare("page")
     ELSE /\ view.out.entries=SubSeq(r.body.entries,lo,end)
          /\ view.out.at=r.body.at /\ view.out.version="1.0"
          /\ (end=count => view.out.tok=NoToken)
          /\ (end<count => view.out.tok=T(last.key,before.gen[last.site],r.epoch,last.person,last.limit,end)
                             /\ view.saved=view.out.tok)
ReadFrame == /\ (last.cmd\in{"list","openRead","finishRead","readFault"} => view.db=before.db /\ view.serial=before.serial)
             /\ (last.cmd="readFault" => view.out=Bare("fault"))
             /\ (last.cmd="finishRead" /\ ~before.live /\ before.req.gen=before.gen[Primary] => view.out=Bare("denied"))
\* A failed final SQL transaction cannot reverse the earlier physical seal.
CFNSealFrame == last.cmd="cfnSeal" =>
  /\ ~view.ready[Primary] /\ view.del.phase="sealed" /\ view.del.stack=before.stack
  /\ view.out=Bare("sealed") /\ view.db=before.db /\ view.gen=before.gen
  /\ view.stack=before.stack /\ view.owned=before.owned /\ view.history=before.history
  /\ view.journalStack=before.journalStack
CFNReadEligibility == last.cmd\in{"list","put"} /\ Can(last) /\ before.live
                       /\ last.site=Primary /\ before.gen[Primary]#0 /\ ~before.ready[Primary] =>
  view.out=Bare("node") /\ view.db=before.db
CFNAdmission == last.cmd="cfnStage" =>
  LET d==before.del
      hasData==\E k \in Kinds: before.db[K(Primary,k)]#None
      stale==d.stack#before.stack \/ ~before.owned[Primary]
      wrongJournal==hasData /\ (before.journalStack#d.stack \/ before.gen[Primary]=0 \/
         (\E k \in Kinds: LET r==before.db[K(Primary,k)] IN r#None /\ r.gen#before.gen[Primary]))
  IN /\ view.db=before.db /\ view.gen=before.gen /\ view.history=before.history
     /\ view.owned=before.owned /\ view.stack=before.stack /\ view.ready=before.ready
     /\ (stale => view.del=NoCFNTx /\ view.out=Bare("stack"))
     /\ (~stale /\ wrongJournal => view.del=NoCFNTx /\ view.out=Bare("journal"))
     /\ (~stale /\ ~wrongJournal =>
         /\ view.out=Bare("stagedDelete") /\ view.del.phase="staged" /\ view.del.stack=before.stack
         /\ view.del.fence=(IF hasData THEN before.gen[Primary] ELSE 0)
         /\ view.del.journal=before.gen[Primary] /\ view.del.remaining=0 /\ ~view.del.owned
         /\ view.del.history=before.stack
         /\ (\A k \in Keys: view.del.rows[k]=(IF k[1]=Primary THEN None ELSE before.db[k])))
CFNPrivateCheck == last.cmd\in{"cfnSurvivor","cfnJournalDrift"} =>
  /\ before.del.phase="staged" /\ before.del.fence>0
  /\ view.db=before.db /\ view.gen=before.gen /\ view.owned=before.owned
  /\ view.history=before.history /\ view.stack=before.stack /\ view.ready=before.ready
  /\ IF last.cmd="cfnSurvivor"
     THEN view.del.rows[OtherKey]=before.db[OtherKey] /\ view.del.rows[OtherKey]#None
     ELSE view.del.journal#before.del.fence
CFNRefusalFrame == last.cmd\in{"cfnFinal","cfnVeto"} =>
  LET d==before.del
      survivor==\E k \in Kinds: d.rows[K(Primary,k)]#None
      drift==d.fence#0 /\ d.fence#d.journal
      reason==IF survivor THEN "survivor" ELSE IF drift THEN "changedJournal" ELSE "commitFault"
  IN (survivor \/ drift \/ last.cmd="cfnVeto") =>
       view=[before EXCEPT !.del=NoCFNTx,!.out=Bare(reason)]
CFNCommittedFrame == last.cmd="cfnFinal" /\ NoTargetRows(before.del.rows)
                       /\ (before.del.fence=0 \/ before.del.journal=before.del.fence) =>
  /\ view.out=Bare("deleted") /\ view.del=NoCFNTx /\ view.stack=0
  /\ ~view.owned[Primary] /\ ~view.ready[Primary] /\ view.history=before.del.stack
  /\ view.gen=before.gen /\ view.journalStack=before.journalStack
  /\ view.serial=before.serial /\ view.saved=before.saved
  /\ (\A k\in Keys: IF k[1]=Primary THEN view.db[k]=None ELSE view.db[k]=before.db[k])
  /\ (\A s\in Sites\{Primary}: view.owned[s]=before.owned[s] /\ view.ready[s]=before.ready[s])

=============================================================================
