------------------------ MODULE GreengrassDeployments ------------------------
EXTENDS Naturals, FiniteSets
CONSTANTS Ids, Targets, Versions
VARIABLES status, tgt, rev, revs, comps, permit, op, prior, priorStatus, used
vars == <<status,tgt,rev,revs,comps,permit,op,prior,priorStatus,used>>
State == <<status,tgt,rev,revs,comps>>
Statuses == {"absent","ACTIVE","CANCELED","deleted"}
Init == /\ status=[d \in Ids |-> "absent"] /\ tgt=[d \in Ids |-> "none"] /\ rev=[d \in Ids |-> 0]
        /\ revs=[t \in Targets |-> 0] /\ comps={} /\ permit=TRUE /\ op="none"
        /\ prior = <<[d \in Ids |-> "absent"],[d \in Ids |-> "none"],[d \in Ids |-> 0],[t \in Targets |-> 0],{}>>
        /\ priorStatus="absent" /\ used="none"

\* CreateDeployment: authorized, the target exists, the version is stored.
\* The new revision cancels the target's active one and takes the next number.
Create(d,t,v,allowed,target) ==
  LET ok == allowed /\ target /\ v \in comps
  IN /\ status[d]="absent" /\ revs[t] < Cardinality(Ids)
     /\ prior'=State /\ priorStatus'=status[d] /\ op'="create" /\ used'=v
     /\ permit'=(allowed /\ target /\ v \in comps)
     /\ status'=IF ok THEN [e \in Ids |-> IF e=d THEN "ACTIVE"
                                         ELSE IF tgt[e]=t /\ status[e]="ACTIVE" THEN "CANCELED" ELSE status[e]]
                ELSE status
     /\ tgt'=IF ok THEN [tgt EXCEPT ![d]=t] ELSE tgt
     /\ rev'=IF ok THEN [rev EXCEPT ![d]=revs[t]+1] ELSE rev
     /\ revs'=IF ok THEN [revs EXCEPT ![t]=revs[t]+1] ELSE revs
     /\ UNCHANGED comps

Cancel(d,allowed) ==
  LET ok == allowed /\ status[d]="ACTIVE"
  IN /\ status[d] \in {"ACTIVE","CANCELED"}
     /\ prior'=State /\ priorStatus'=status[d] /\ op'="cancel" /\ used'="none"
     /\ permit'=(allowed /\ status[d]="ACTIVE")
     /\ status'=IF ok THEN [status EXCEPT ![d]="CANCELED"] ELSE status
     /\ UNCHANGED <<tgt,rev,revs,comps>>

\* DeleteDeployment: an active deployment must be canceled first.
Delete(d,allowed) ==
  LET ok == allowed /\ status[d]="CANCELED"
  IN /\ status[d] \in {"ACTIVE","CANCELED"}
     /\ prior'=State /\ priorStatus'=status[d] /\ op'="delete" /\ used'="none"
     /\ permit'=(allowed /\ status[d]="CANCELED")
     /\ status'=IF ok THEN [status EXCEPT ![d]="deleted"] ELSE status
     /\ revs'=revs /\ UNCHANGED <<tgt,rev,comps>>

CreateVersion(v,allowed) ==
  LET ok == allowed /\ v \notin comps
  IN /\ prior'=State /\ priorStatus'="absent" /\ op'="version" /\ used'=v
     /\ permit'=(allowed /\ v \notin comps)
     /\ comps'=IF ok THEN comps \cup {v} ELSE comps
     /\ UNCHANGED <<status,tgt,rev,revs>>

DeleteVersion(v,allowed) ==
  LET ok == allowed /\ v \in comps
  IN /\ prior'=State /\ priorStatus'="absent" /\ op'="deleteVersion" /\ used'=v
     /\ permit'=(allowed /\ v \in comps)
     /\ comps'=IF ok THEN comps \ {v} ELSE comps
     /\ UNCHANGED <<status,tgt,rev,revs>>

Next == \/ \E d \in Ids, t \in Targets, v \in Versions, a,x \in BOOLEAN : Create(d,t,v,a,x)
        \/ \E d \in Ids, a \in BOOLEAN : Cancel(d,a) \/ Delete(d,a)
        \/ \E v \in Versions, a \in BOOLEAN : CreateVersion(v,a) \/ DeleteVersion(v,a)

TypeOK == /\ status \in [Ids -> Statuses] /\ rev \in [Ids -> 0..Cardinality(Ids)]
          /\ revs \in [Targets -> 0..Cardinality(Ids)] /\ comps \subseteq Versions /\ permit \in BOOLEAN
Live(d) == status[d] \in {"ACTIVE","CANCELED"}
OneActivePerTarget == \A t \in Targets : Cardinality({d \in Ids : tgt[d]=t /\ status[d]="ACTIVE"}) <= 1
ActiveIsLatest == \A d \in Ids : status[d]="ACTIVE" => rev[d]=revs[tgt[d]]
RevisionsUnique == \A d,e \in Ids : (d # e /\ status[d] # "absent" /\ status[e] # "absent" /\ tgt[d]=tgt[e]) => rev[d] # rev[e]
RefusedWriteFrame == ~permit => State=prior
DeleteOnlyCanceled == (op="delete" /\ permit) => priorStatus="CANCELED"
CancelOnlyActive == (op="cancel" /\ permit) => priorStatus="ACTIVE"
DeployedVersionStored == (op="create" /\ permit) => used \in comps
=============================================================================
