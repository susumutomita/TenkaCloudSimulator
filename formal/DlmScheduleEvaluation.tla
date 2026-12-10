----------------------- MODULE DlmScheduleEvaluation -----------------------
EXTENDS Naturals, FiniteSets
VARIABLES now, state, rows, before, last, shown, shownState, readAt, snapshots
vars == <<now,state,rows,before,last,shown,shownState,readAt,snapshots>>
Occ == {1,3}
Init == /\ now=0 /\ state="none" /\ rows=0 /\ before=0 /\ last="none"
        /\ shown={} /\ shownState="none" /\ readAt=0 /\ snapshots=0

Create(valid) == /\ state="none" /\ before'=rows /\ last'=IF valid THEN "stored" ELSE "refused"
                 /\ state'=IF valid THEN "enabled" ELSE state
                 /\ rows'=IF valid THEN 1 ELSE rows
                 /\ UNCHANGED <<now,shown,shownState,readAt,snapshots>>
Toggle == /\ state # "none" /\ state'=IF state="enabled" THEN "disabled" ELSE "enabled"
          /\ UNCHANGED <<now,rows,before,last,shown,shownState,readAt,snapshots>>
Tick == /\ now < 3 /\ now'=now+1
        /\ UNCHANGED <<state,rows,before,last,shown,shownState,readAt,snapshots>>
Evaluate == /\ state # "none" /\ readAt'=now /\ shownState'=state
            /\ shown'=IF state="enabled" THEN {t \in Occ : t > now} ELSE {}
            /\ UNCHANGED <<now,state,rows,before,last,snapshots>>
Delete == /\ state # "none" /\ state'="none" /\ rows'=0 /\ shown'={} /\ shownState'="none"
          /\ UNCHANGED <<now,before,last,readAt,snapshots>>
Next == (\E v \in BOOLEAN : Create(v)) \/ Toggle \/ Tick \/ Evaluate \/ Delete \/ UNCHANGED vars

TypeOK == /\ state \in {"none","enabled","disabled"} /\ rows \in 0..1 /\ now \in 0..3
          /\ shown \subseteq Occ /\ snapshots \in 0..1
StrictlyFuture == \A t \in shown : t > readAt
DisabledListsNothing == shownState # "enabled" => shown = {}
CompleteEvaluation == shownState = "enabled" => shown = {t \in Occ : t > readAt}
RefusedStoresNothing == last = "refused" => rows = before
DeleteLeavesNothing == state = "none" => rows = 0
NoSnapshotCreated == snapshots = 0
=============================================================================
