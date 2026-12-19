------------------------------ MODULE SageMakerStudio ------------------------------
EXTENDS Naturals, Sequences
VARIABLES rows, nextId, prior, last, permit, tr, tn, shown, readRegion
vars == <<rows,nextId,prior,last,permit,tr,tn,shown,readRegion>>
Regions == {"r1","r2"}
Ids == <<"p0","p1","p2","p3">>
Names == {"a","p0"}
Init == /\ rows={} /\ nextId=0 /\ prior={} /\ last="none" /\ permit=FALSE
        /\ tr="r1" /\ tn="a" /\ shown={} /\ readRegion="r1"

Create(r,n,allowed,supported) ==
  LET found == \E x \in rows : x.region=r /\ x.name=n
      ok == allowed /\ supported /\ ~found /\ nextId<4
  IN /\ rows'=IF ok THEN rows \cup {[region|->r,name|->n,id|->Ids[nextId+1],provisioned|->FALSE]} ELSE rows
     /\ nextId'=IF ok THEN nextId+1 ELSE nextId
     /\ prior'=rows /\ last'="create"
     /\ permit'=(allowed /\ supported /\ ~found /\ nextId<4)
     /\ UNCHANGED <<tr,tn,shown,readRegion>>

Delete(r,n,allowed) ==
  LET found == \E x \in rows : x.region=r /\ x.name=n
      gone == {x \in rows : x.region=r /\ x.name=n}
      ok == allowed /\ found
  IN /\ rows'=IF ok THEN rows \ gone ELSE rows
     /\ prior'=rows /\ last'="delete" /\ tr'=r /\ tn'=n
     /\ permit'=(allowed /\ found)
     /\ UNCHANGED <<nextId,shown,readRegion>>

List(r,allowed) ==
  /\ shown'=IF allowed THEN {x \in rows : x.region=r} ELSE {}
  /\ readRegion'=r /\ last'="list" /\ prior'=rows /\ permit'=allowed
  /\ UNCHANGED <<rows,nextId,tr,tn>>

Next == (\E r \in Regions, n \in Names, a,s \in BOOLEAN : Create(r,n,a,s))
        \/ (\E r \in Regions, n \in Names, a \in BOOLEAN : Delete(r,n,a))
        \/ (\E r \in Regions, a \in BOOLEAN : List(r,a))
        \/ UNCHANGED vars

TypeOK == /\ nextId \in 0..4 /\ last \in {"none","create","delete","list"} /\ permit \in BOOLEAN
          /\ \A x \in rows : x.region \in Regions /\ x.name \in Names /\ x.id \in {"p0","p1","p2","p3"}
UniqueName == \A x,y \in rows : (x.region=y.region /\ x.name=y.name) => x=y
UniqueId == \A x,y \in rows : x.id=y.id => x=y
FailedWriteFrame == (last # "none" /\ ~permit) => rows=prior
NothingProvisioned == \A x \in rows : x.provisioned=FALSE
DeleteIsScoped == (last="delete" /\ permit) => rows={x \in prior : ~(x.region=tr /\ x.name=tn)}
RegionIsolation == (last="list") => \A x \in shown : x.region=readRegion
DeniedListDisclosesNothing == (last="list" /\ ~permit) => shown={}
==================================================================================
