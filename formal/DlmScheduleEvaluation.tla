----------------------- MODULE DlmScheduleEvaluation -----------------------
EXTENDS Naturals, FiniteSets
VARIABLES now, state, rows, before, last, shown, shownState, readAt, step, expanded
vars == <<now,state,rows,before,last,shown,shownState,readAt,step,expanded>>
Occ == {1,3}
Init == /\ now=0 /\ state="none" /\ rows=0 /\ before=0 /\ last="none"
        /\ shown={} /\ shownState="none" /\ readAt=0 /\ step=0 /\ expanded={}

Create(valid) == /\ state="none" /\ before'=rows /\ last'=IF valid THEN "stored" ELSE "refused"
                 /\ state'=IF valid THEN "enabled" ELSE state
                 /\ rows'=IF valid THEN 1 ELSE rows
                 /\ UNCHANGED <<now,shown,shownState,readAt,step,expanded>>
Toggle == /\ state # "none" /\ state'=IF state="enabled" THEN "disabled" ELSE "enabled"
          /\ UNCHANGED <<now,rows,before,last,shown,shownState,readAt,step,expanded>>
Tick == /\ now < 3 /\ now'=now+1
        /\ UNCHANGED <<state,rows,before,last,shown,shownState,readAt,step,expanded>>
Evaluate == /\ state # "none" /\ readAt'=now /\ shownState'=state
            /\ shown'=IF state="enabled" THEN {t \in Occ : t > now} ELSE {}
            /\ UNCHANGED <<now,state,rows,before,last,step,expanded>>
Delete == /\ state # "none" /\ state'="none" /\ rows'=0 /\ shown'={} /\ shownState'="none"
          /\ UNCHANGED <<now,before,last,readAt,step,expanded>>
\* A cron field a/n runs from a to the end of the field range, also for n=1.
\* The field range is 1..3 and the start is 1.
Expand(n) == {v \in 1..3 : (v-1) % n = 0}
Parse == /\ \E n \in 1..2 : step'=n /\ expanded'=Expand(n)
         /\ UNCHANGED <<now,state,rows,before,last,shown,shownState,readAt>>
Next == Parse \/ (\E v \in BOOLEAN : Create(v)) \/ Toggle \/ Tick \/ Evaluate \/ Delete \/ UNCHANGED vars

TypeOK == /\ state \in {"none","enabled","disabled"} /\ rows \in 0..1 /\ now \in 0..3
          /\ shown \subseteq Occ /\ step \in 0..2 /\ expanded \subseteq 1..3
StrictlyFuture == \A t \in shown : t > readAt
DisabledListsNothing == shownState # "enabled" => shown = {}
CompleteEvaluation == shownState = "enabled" => shown = {t \in Occ : t > readAt}
RefusedStoresNothing == last = "refused" => rows = before
DeleteLeavesNothing == state = "none" => rows = 0
StepExpansion == step # 0 => expanded = {v \in 1..3 : (v-1) % step = 0}
=============================================================================
