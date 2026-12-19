---------------------- MODULE ServerlessRepoVersions ----------------------
EXTENDS Naturals, Sequences, FiniteSets
VARIABLES phase, app, vs, prior, priorApp, op, permit, shown, shared, gone, priorShared, priorGone, target
vars == <<phase,app,vs,prior,priorApp,op,permit,shown,shared,gone,priorShared,priorGone,target>>
Limit == 2
Names == {"v1","v2","v3"}
\* Organizations named in PrincipalOrgIDs of the application policy.
Orgs == {"o1","o2"}
PhaseSet == {"ready","finished","seen"}
Range(s) == {s[i] : i \in 1..Len(s)}
Init == /\ phase="ready" /\ app=FALSE /\ vs = <<>> /\ prior = <<>> /\ priorApp=FALSE
        /\ op="none" /\ permit=FALSE /\ shown="none"
        /\ shared={} /\ gone={} /\ priorShared={} /\ priorGone={} /\ target="none"
Snapshot == priorShared'=shared /\ priorGone'=gone

CreateOk(withVersion, valid, allowed) == allowed /\ valid /\ ~app
Create(withVersion, v, valid, allowed) ==
  LET ok == CreateOk(withVersion, valid, allowed)
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=vs /\ priorApp'=app
     /\ op'=IF withVersion THEN "createWith" ELSE "createBare"
     /\ permit'=CreateOk(withVersion, valid, allowed)
     /\ app'=IF ok THEN TRUE ELSE app
     /\ vs'=IF ok /\ withVersion THEN <<v>> ELSE vs
     /\ Snapshot /\ UNCHANGED <<shown,shared,gone,target>>

AddOk(v, valid, allowed) == allowed /\ valid /\ app /\ v \notin Range(vs) /\ Len(vs) < Limit
Add(v, valid, allowed) ==
  LET ok == AddOk(v, valid, allowed)
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=vs /\ priorApp'=app /\ op'="add"
     /\ permit'=AddOk(v, valid, allowed)
     /\ vs'=IF ok THEN Append(vs, v) ELSE vs
     /\ Snapshot /\ UNCHANGED <<app,shown,shared,gone,target>>

DeleteOk(allowed) == allowed /\ app
Delete(allowed) ==
  LET ok == DeleteOk(allowed)
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=vs /\ priorApp'=app /\ op'="delete"
     /\ permit'=DeleteOk(allowed)
     /\ app'=IF ok THEN FALSE ELSE app
     /\ vs'=IF ok THEN <<>> ELSE vs
     /\ shared'=IF ok THEN {} ELSE shared
     /\ gone'=IF ok THEN {} ELSE gone
     /\ Snapshot /\ UNCHANGED <<shown,target>>

\* PutApplicationPolicy naming organization o in PrincipalOrgIDs.
ShareOk(o, allowed) == allowed /\ app /\ o \notin gone
Share(o, allowed) ==
  LET ok == ShareOk(o, allowed)
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=vs /\ priorApp'=app /\ op'="share"
     /\ permit'=ShareOk(o, allowed)
     /\ shared'=IF ok THEN shared \cup {o} ELSE shared
     /\ target'=o /\ Snapshot /\ UNCHANGED <<app,vs,shown,gone>>

\* UnshareApplication: only the management account of o, and only while a
\* statement names o; o can never be named again.
UnshareOk(o, allowed, manages) == allowed /\ manages /\ app /\ o \in shared
Unshare(o, allowed, manages) ==
  LET ok == UnshareOk(o, allowed, manages)
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=vs /\ priorApp'=app /\ op'="unshare"
     /\ permit'=UnshareOk(o, allowed, manages)
     /\ shared'=IF ok THEN shared \ {o} ELSE shared
     /\ gone'=IF ok THEN gone \cup {o} ELSE gone
     /\ target'=o /\ Snapshot /\ UNCHANGED <<app,vs,shown>>

Read == /\ phase="finished" /\ phase'="seen" /\ op'="read"
        /\ shown'=IF Len(vs)=0 THEN "none" ELSE vs[Len(vs)]
        /\ UNCHANGED <<app,vs,prior,priorApp,permit,shared,gone,priorShared,priorGone,target>>
Reopen == /\ phase \in {"finished","seen"} /\ phase'="ready" /\ prior'=vs /\ priorApp'=app
          /\ Snapshot /\ UNCHANGED <<app,vs,op,permit,shown,shared,gone,target>>
Next == (\E w,valid,allowed \in BOOLEAN, v \in Names : Create(w, v, valid, allowed))
        \/ (\E v \in Names, valid,allowed \in BOOLEAN : Add(v, valid, allowed))
        \/ (\E allowed \in BOOLEAN : Delete(allowed))
        \/ (\E o \in Orgs, allowed \in BOOLEAN : Share(o, allowed))
        \/ (\E o \in Orgs, allowed, manages \in BOOLEAN : Unshare(o, allowed, manages))
        \/ Read \/ Reopen \/ UNCHANGED vars

TypeOK == /\ phase \in PhaseSet /\ app \in BOOLEAN /\ vs \in Seq(Names) /\ permit \in BOOLEAN
          /\ shared \subseteq Orgs /\ gone \subseteq Orgs
FailedWriteFrame == (phase="finished" /\ ~permit) => (vs=prior /\ app=priorApp /\ shared=priorShared /\ gone=priorGone)
AtomicCreate == (phase="finished" /\ permit /\ op="createWith") => (app /\ Len(vs)=1)
NoDuplicates == Len(vs)=Cardinality(Range(vs))
BoundedVersions == Len(vs) <= Limit
NoOrphans == ~app => (Len(vs) = 0 /\ shared = {} /\ gone = {})
UnshareRecorded == (phase="finished" /\ permit /\ op="unshare") => (target \in gone /\ target \notin shared /\ target \in priorShared)
NoReshare == shared \cap gone = {}
LatestIsNewest == phase="seen" => shown=IF Len(vs)=0 THEN "none" ELSE vs[Len(vs)]
=============================================================================
