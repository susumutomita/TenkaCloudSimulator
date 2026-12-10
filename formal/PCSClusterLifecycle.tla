------------------------- MODULE PCSClusterLifecycle -------------------------
EXTENDS Naturals, FiniteSets
CONSTANT Cap
VARIABLES cl, grp, upd, acheck, ucheck, ok, prior
vars == <<cl,grp,upd,acheck,ucheck,ok,prior>>
Clusters == {1,2}
Groups == {1,2}
Statuses == {"absent","CREATING","ACTIVE"}
Blank == [status |-> "absent", max |-> 0]
Frame == [cl |-> cl, grp |-> grp, upd |-> upd]

Init == /\ cl=[k \in Clusters |-> "absent"] /\ grp=[g \in Groups |-> Blank] /\ upd=0
        /\ acheck=TRUE /\ ucheck=TRUE /\ ok=TRUE /\ prior=[cl |-> cl, grp |-> grp, upd |-> upd]

Total(f) == (IF f[1].status # "absent" THEN f[1].max ELSE 0) + (IF f[2].status # "absent" THEN f[2].max ELSE 0)
Creating == {k \in Clusters : cl[k]="CREATING"}

\* A refused request leaves the frame as it was; an accepted one replaces it.
Request(valid,nextCl,nextGrp,nextUpd,nextA,nextU) ==
  /\ prior'=Frame /\ ok'=valid
  /\ cl'=IF valid THEN nextCl ELSE cl
  /\ grp'=IF valid THEN nextGrp ELSE grp
  /\ upd'=IF valid THEN nextUpd ELSE upd
  /\ acheck'=IF valid THEN nextA ELSE acheck
  /\ ucheck'=IF valid THEN nextU ELSE ucheck

\* Only one cluster of a Region can be CREATING.
CreateCluster(k) ==
  Request(cl[k]="absent" /\ Creating={}, [cl EXCEPT ![k]="CREATING"], grp, upd, acheck, ucheck)

\* A group is admitted into an ACTIVE cluster, within the node count of its size.
CreateGroup(g,m) ==
  LET valid == cl[1]="ACTIVE" /\ grp[g].status="absent" /\ Total(grp)+m <= Cap
  IN Request(valid, cl, [grp EXCEPT ![g]=[status |-> "CREATING", max |-> m]], upd, cl[1]="ACTIVE", ucheck)

\* A group is updated only while ACTIVE, again within the node count.
UpdateGroup(g,m) ==
  LET valid == grp[g].status="ACTIVE" /\ Total(grp)-grp[g].max+m <= Cap
  IN Request(valid, cl, [grp EXCEPT ![g].max=m], upd, acheck, ucheck)

\* UpdateCluster needs an ACTIVE cluster whose groups are all ACTIVE.
Settled == cl[1]="ACTIVE" /\ \A g \in Groups : grp[g].status \in {"absent","ACTIVE"}
UpdateCluster ==
  LET valid == Settled
  IN Request(valid, cl, grp, (upd+1) % 2, acheck, Settled)

DeleteGroup(g) ==
  Request(grp[g].status="ACTIVE", cl, [grp EXCEPT ![g]=Blank], upd, acheck, ucheck)

\* A cluster with a group cannot be deleted.
DeleteCluster(k) ==
  Request(cl[k]="ACTIVE" /\ (k=1 => \A g \in Groups : grp[g].status="absent"), [cl EXCEPT ![k]="absent"], grp, upd, acheck, ucheck)

\* The engine clock ends the creation of everything that is CREATING.
Tick == /\ \E k \in Clusters : cl[k]="CREATING" \/ \E g \in Groups : grp[g].status="CREATING"
        /\ cl'=[k \in Clusters |-> IF cl[k]="CREATING" THEN "ACTIVE" ELSE cl[k]]
        /\ grp'=[g \in Groups |-> IF grp[g].status="CREATING" THEN [grp[g] EXCEPT !.status="ACTIVE"] ELSE grp[g]]
        /\ upd'=upd /\ acheck'=acheck /\ ucheck'=ucheck /\ ok'=TRUE /\ prior'=[cl |-> cl', grp |-> grp', upd |-> upd]

Next == \/ \E k \in Clusters : CreateCluster(k) \/ DeleteCluster(k)
        \/ \E g \in Groups, m \in 0..Cap : CreateGroup(g,m) \/ UpdateGroup(g,m)
        \/ \E g \in Groups : DeleteGroup(g)
        \/ UpdateCluster
        \/ Tick

TypeOK == /\ cl \in [Clusters -> Statuses]
          /\ grp \in [Groups -> [status : Statuses, max : 0..Cap]]
          /\ upd \in 0..1 /\ acheck \in BOOLEAN /\ ucheck \in BOOLEAN /\ ok \in BOOLEAN
OneCreating == Cardinality(Creating) <= 1
ChildNeedsCluster == (\E g \in Groups : grp[g].status # "absent") => cl[1] # "absent"
CapRespected == Total(grp) <= Cap
AdmittedIntoActive == acheck
UpdatedSettled == ucheck
RefusedFrame == ~ok => (cl=prior.cl /\ grp=prior.grp /\ upd=prior.upd)
=============================================================================
