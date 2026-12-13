---------------------- MODULE ServerlessRepoVersions ----------------------
EXTENDS Naturals, Sequences, FiniteSets
VARIABLES phase, app, vs, prior, priorApp, op, permit, shown
vars == <<phase,app,vs,prior,priorApp,op,permit,shown>>
Limit == 2
Names == {"v1","v2","v3"}
PhaseSet == {"ready","finished","seen"}
Range(s) == {s[i] : i \in 1..Len(s)}
Init == /\ phase="ready" /\ app=FALSE /\ vs = <<>> /\ prior = <<>> /\ priorApp=FALSE
        /\ op="none" /\ permit=FALSE /\ shown="none"

CreateOk(withVersion, valid, allowed) == allowed /\ valid /\ ~app
Create(withVersion, v, valid, allowed) ==
  LET ok == CreateOk(withVersion, valid, allowed)
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=vs /\ priorApp'=app
     /\ op'=IF withVersion THEN "createWith" ELSE "createBare"
     /\ permit'=CreateOk(withVersion, valid, allowed)
     /\ app'=IF ok THEN TRUE ELSE app
     /\ vs'=IF ok /\ withVersion THEN <<v>> ELSE vs
     /\ UNCHANGED shown

AddOk(v, valid, allowed) == allowed /\ valid /\ app /\ v \notin Range(vs) /\ Len(vs) < Limit
Add(v, valid, allowed) ==
  LET ok == AddOk(v, valid, allowed)
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=vs /\ priorApp'=app /\ op'="add"
     /\ permit'=AddOk(v, valid, allowed)
     /\ vs'=IF ok THEN Append(vs, v) ELSE vs
     /\ UNCHANGED <<app,shown>>

DeleteOk(allowed) == allowed /\ app
Delete(allowed) ==
  LET ok == DeleteOk(allowed)
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=vs /\ priorApp'=app /\ op'="delete"
     /\ permit'=DeleteOk(allowed)
     /\ app'=IF ok THEN FALSE ELSE app
     /\ vs'=IF ok THEN <<>> ELSE vs
     /\ UNCHANGED shown

Read == /\ phase="finished" /\ phase'="seen" /\ op'="read"
        /\ shown'=IF Len(vs)=0 THEN "none" ELSE vs[Len(vs)]
        /\ UNCHANGED <<app,vs,prior,priorApp,permit>>
Reopen == /\ phase \in {"finished","seen"} /\ phase'="ready" /\ prior'=vs /\ priorApp'=app
          /\ UNCHANGED <<app,vs,op,permit,shown>>
Next == (\E w,valid,allowed \in BOOLEAN, v \in Names : Create(w, v, valid, allowed))
        \/ (\E v \in Names, valid,allowed \in BOOLEAN : Add(v, valid, allowed))
        \/ (\E allowed \in BOOLEAN : Delete(allowed))
        \/ Read \/ Reopen \/ UNCHANGED vars

TypeOK == /\ phase \in PhaseSet /\ app \in BOOLEAN /\ vs \in Seq(Names) /\ permit \in BOOLEAN
FailedWriteFrame == (phase="finished" /\ ~permit) => (vs=prior /\ app=priorApp)
AtomicCreate == (phase="finished" /\ permit /\ op="createWith") => (app /\ Len(vs)=1)
NoDuplicates == Len(vs)=Cardinality(Range(vs))
BoundedVersions == Len(vs) <= Limit
NoOrphans == ~app => Len(vs) = 0
LatestIsNewest == phase="seen" => shown=IF Len(vs)=0 THEN "none" ELSE vs[Len(vs)]
=============================================================================
