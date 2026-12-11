------------------------- MODULE DataPipelineCopyRun -------------------------
EXTENDS Naturals
VARIABLES run, defValid, passOk, due, out, before, writes, base, acts, canceled, lastSrc, lastPerm
vars == <<run,defValid,passOk,due,out,before,writes,base,acts,canceled,lastSrc,lastPerm>>
RunSet == {"none","scheduled","finished","failed","canceled"}

Init == /\ run="none" /\ defValid \in BOOLEAN /\ passOk \in BOOLEAN /\ due=FALSE /\ out="old" /\ before="old"
        /\ writes=0 /\ base=0 /\ acts=0 /\ canceled=FALSE /\ lastSrc=TRUE /\ lastPerm=TRUE

\* ActivatePipeline records one run only for a definition that passes validation and
\* only when the caller may pass the role it names (iam:PassRole).
\* A run that has not started is canceled by the new one.
Activate == /\ defValid /\ passOk /\ acts<2 /\ acts'=acts+1
            /\ run'="scheduled" /\ due'=FALSE /\ before'=out /\ base'=writes /\ canceled'=FALSE
            /\ UNCHANGED <<defValid,passOk,out,writes,lastSrc,lastPerm>>

\* The engine clock reaches the start time of the scheduled run.
Tick == /\ run="scheduled" /\ ~due /\ due'=TRUE
        /\ UNCHANGED <<run,defValid,passOk,out,before,writes,base,acts,canceled,lastSrc,lastPerm>>

\* DeactivatePipeline with cancelActive, or DeletePipeline, before the run started.
Cancel == /\ run="scheduled" /\ run'="canceled" /\ canceled'=TRUE
          /\ UNCHANGED <<defValid,passOk,due,out,before,writes,base,acts,lastSrc,lastPerm>>

\* The first read at or after the start time runs the copy in one transaction:
\* either the output holds the new bytes and one new version, or nothing changed.
Execute(src,perm) ==
  LET ok == src /\ perm
  IN /\ run="scheduled" /\ due
     /\ run'=IF ok THEN "finished" ELSE "failed"
     /\ out'=IF ok THEN "new" ELSE out
     /\ writes'=IF ok THEN writes+1 ELSE writes
     /\ lastSrc'=src /\ lastPerm'=perm
     /\ UNCHANGED <<defValid,passOk,due,before,base,acts,canceled>>

Next == Activate \/ Tick \/ Cancel \/ (\E s,p \in BOOLEAN : Execute(s,p)) \/ UNCHANGED vars

TypeOK == /\ run \in RunSet /\ defValid \in BOOLEAN /\ passOk \in BOOLEAN /\ due \in BOOLEAN
          /\ out \in {"old","new"} /\ writes \in 0..4 /\ acts \in 0..2
InvalidNeverActivates == run # "none" => defValid
PassRoleRequired == run # "none" => passOk
NoEarlyCopy == (run="scheduled") => out=before
UnsuccessfulLeavesOutput == (run="failed" \/ run="canceled") => out=before
CanceledNeverCopies == canceled => out=before
FinishedCopiesOnce == (run="finished") => (out="new" /\ writes=base+1)
RoleGate == (run="finished") => (lastSrc /\ lastPerm)
ExecutedOnlyWhenDue == (run="finished" \/ run="failed") => due
=============================================================================
