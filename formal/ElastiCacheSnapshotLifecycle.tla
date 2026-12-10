---------------------------- MODULE ElastiCacheSnapshotLifecycle ----------------------------
EXTENDS Naturals
VARIABLES clock, exists, created, trans, since, snap, snapSince, op, ok, prior, priorState, priorSnap, seen
vars == <<clock,exists,created,trans,since,snap,snapSince,op,ok,prior,priorState,priorSnap,seen>>
Delay == 2
Last == 6
\* The reported status is a function of the stored times and the clock; no timer writes it.
Reported == IF ~exists THEN "gone"
            ELSE IF clock - created < Delay THEN "creating"
            ELSE IF trans # "none" /\ clock - since < Delay THEN trans
            ELSE "available"
SnapReported == IF ~snap THEN "gone" ELSE IF clock - snapSince < Delay THEN "creating" ELSE "available"
Stored == <<exists,created,trans,since,snap,snapSince>>
Note(k, accepted) == /\ op'=k /\ ok'=accepted /\ prior'=Stored /\ priorState'=Reported /\ priorSnap'=SnapReported
Init == /\ clock=0 /\ exists=FALSE /\ created=0 /\ trans="none" /\ since=0 /\ snap=FALSE /\ snapSince=0
        /\ op="none" /\ ok=TRUE /\ prior = <<FALSE,0,"none",0,FALSE,0>> /\ priorState="gone" /\ priorSnap="gone" /\ seen="gone"

Tick == /\ clock < Last /\ clock'=clock+1 /\ op'="tick"
        /\ UNCHANGED <<exists,created,trans,since,snap,snapSince,ok,prior,priorState,priorSnap,seen>>

Create == /\ ~exists /\ exists'=TRUE /\ created'=clock /\ trans'="none" /\ since'=0
          /\ Note("create", TRUE) /\ UNCHANGED <<clock,snap,snapSince,seen>>

Modify ==
  LET accepted == Reported="available"
  IN /\ exists /\ Note("modify", accepted)
     /\ trans'=IF accepted THEN "modifying" ELSE trans
     /\ since'=IF accepted THEN clock ELSE since
     /\ UNCHANGED <<clock,exists,created,snap,snapSince,seen>>

TakeSnapshot ==
  LET accepted == Reported="available" /\ ~snap
  IN /\ exists /\ Note("snapshot", accepted)
     /\ trans'=IF accepted THEN "snapshotting" ELSE trans
     /\ since'=IF accepted THEN clock ELSE since
     /\ snap'=(snap \/ accepted)
     /\ snapSince'=IF accepted THEN clock ELSE snapSince
     /\ UNCHANGED <<clock,exists,created,seen>>

Delete ==
  LET accepted == Reported="available"
  IN /\ exists /\ Note("delete", accepted)
     /\ exists'=(exists /\ ~accepted)
     /\ UNCHANGED <<clock,created,trans,since,snap,snapSince,seen>>

\* The final snapshot and the removal of its source are one step or no step.
FinalDelete ==
  LET accepted == Reported="available" /\ ~snap
  IN /\ exists /\ Note("finaldelete", accepted)
     /\ exists'=(exists /\ ~accepted)
     /\ snap'=(snap \/ accepted)
     /\ snapSince'=IF accepted THEN clock ELSE snapSince
     /\ UNCHANGED <<clock,created,trans,since,seen>>

DeleteSnapshot ==
  LET accepted == SnapReported="available"
  IN /\ snap /\ Note("deletesnap", accepted)
     /\ snap'=(snap /\ ~accepted)
     /\ UNCHANGED <<clock,exists,created,trans,since,snapSince,seen>>

Read == /\ Note("read", TRUE) /\ seen' = <<Reported,SnapReported>>
        /\ UNCHANGED <<clock,exists,created,trans,since,snap,snapSince>>

Next == Tick \/ Create \/ Modify \/ TakeSnapshot \/ Delete \/ FinalDelete \/ DeleteSnapshot \/ Read \/ UNCHANGED vars
Writes == {"modify","snapshot","delete","finaldelete","deletesnap"}
TypeOK == /\ exists \in BOOLEAN /\ snap \in BOOLEAN /\ trans \in {"none","modifying","snapshotting"}
          /\ clock \in 0..Last /\ created \in 0..Last /\ since \in 0..Last /\ snapSince \in 0..Last
WriteOnlyWhenAvailable == (op \in {"modify","snapshot","delete","finaldelete"} /\ ok) => priorState="available"
RefusedWriteFrame == (op \in Writes /\ ~ok) => Stored = prior
SnapshotNameIsNew == (op \in {"snapshot","finaldelete"} /\ ok) => (priorSnap="gone" /\ snap /\ snapSince=clock)
FinalSnapshotWithDelete == op="finaldelete" => ((~exists) = ok)
SnapshotOutlivesSource == (op="delete" /\ ok) => (snap = prior[5] /\ snapSince = prior[6])
SnapshotDeletedWhenAvailable == (op="deletesnap" /\ ok) => priorSnap="available"
ReadMatchesClock == op="read" => seen = <<Reported,SnapReported>>
=============================================================================================
