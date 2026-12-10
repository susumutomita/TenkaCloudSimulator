--------------------- MODULE TrustedAdvisorAuthoredState ---------------------
\* The caller-authored state of Trusted Advisor over operator-supplied data:
\* the lifecycle stage of one priority recommendation and the exclusions of
\* a standard recommendation's resources. Checks and recommendations are fixed
\* by the operator file; only lifecycle and exclusion requests write.
EXTENDS Naturals, FiniteSets
VARIABLES stored, stdStored, excl, exclPri, listed, prevStored, prevExcl, prevPri, prevStage, op, last, shown, size
vars == <<stored, stdStored, excl, exclPri, listed, prevStored, prevExcl, prevPri, prevStage, op, last, shown, size>>

Stages == {"pending", "progress", "dismissed", "resolved"}
\* The console actions of the Trusted Advisor Priority user guide.
Trans == {<<"pending", "progress">>, <<"pending", "dismissed">>, <<"pending", "resolved">>,
          <<"progress", "dismissed">>, <<"progress", "resolved">>, <<"dismissed", "progress">>}
Res == {"r1", "r2", "r3"}
Status == [r1 |-> "error", r2 |-> "warning", r3 |-> "ok"]
Rank(s) == CASE s = "error" -> 2 [] s = "warning" -> 1 [] OTHER -> 0
Max == 1   \* the unique-ARN limit of one batch (25 in the implementation)
FileStage == "pending"
Stage == IF stored = "none" \/ ~listed THEN FileStage ELSE stored
Worst(S) == IF \E r \in S : Status[r] = "error" THEN "error"
            ELSE IF \E r \in S : Status[r] = "warning" THEN "warning" ELSE "ok"
Included == {r \in Res : ~excl[r]}

Init == /\ stored = "none" /\ stdStored = "none" /\ excl = [r \in Res |-> FALSE] /\ exclPri = FALSE
        /\ listed = TRUE /\ prevStored = "none" /\ prevExcl = excl /\ prevPri = FALSE
        /\ prevStage = FileStage /\ op = "none" /\ last = "none" /\ shown = "none" /\ size = 0

Snapshot == /\ prevStored' = stored /\ prevExcl' = excl /\ prevPri' = exclPri /\ prevStage' = Stage

Lifecycle(kind, to, allowed, valid) ==
  /\ Snapshot /\ op' = "lifecycle" /\ size' = 0
  /\ IF allowed /\ valid /\ listed /\ kind = "priority" /\ <<Stage, to>> \in Trans
       THEN /\ stored' = to /\ last' = "ok" /\ UNCHANGED stdStored
       ELSE /\ last' = "refused" /\ UNCHANGED <<stored, stdStored>>
  /\ UNCHANGED <<excl, exclPri, listed, shown>>

Exclude(batch, pri, flag, allowed) ==
  /\ Snapshot /\ op' = "exclude" /\ size' = Cardinality(batch) + (IF pri THEN 1 ELSE 0)
  /\ IF allowed /\ Cardinality(batch) + (IF pri THEN 1 ELSE 0) <= Max
       THEN /\ excl' = [r \in Res |-> IF r \in batch THEN flag ELSE excl[r]]
            /\ UNCHANGED exclPri
            \* A successful write removes state of what the file no longer lists.
            /\ stored' = IF listed THEN stored ELSE "none"
            /\ last' = "ok"
       ELSE /\ last' = "refused" /\ UNCHANGED <<excl, exclPri, stored>>
  /\ UNCHANGED <<stdStored, listed, shown>>

Read == /\ shown' = Worst(Included) /\ op' = "read" /\ last' = "read"
        /\ UNCHANGED <<stored, stdStored, excl, exclPri, listed, prevStored, prevExcl, prevPri, prevStage, size>>

Restart(l) == /\ listed' = l /\ op' = "restart" /\ last' = "none"
              /\ UNCHANGED <<stored, stdStored, excl, exclPri, prevStored, prevExcl, prevPri, prevStage, shown, size>>

Next == \/ \E k \in {"priority", "standard"}, to \in Stages, a, v \in BOOLEAN : Lifecycle(k, to, a, v)
        \/ \E b \in SUBSET Res, p, f, a \in BOOLEAN : Exclude(b, p, f, a)
        \/ Read
        \/ \E l \in BOOLEAN : Restart(l)

TypeOK == /\ stored \in Stages \cup {"none"} /\ stdStored \in Stages \cup {"none"}
          /\ excl \in [Res -> BOOLEAN] /\ exclPri \in BOOLEAN /\ listed \in BOOLEAN
          /\ last \in {"none", "ok", "refused", "read"} /\ size \in 0..4
DocumentedTransitions == (op = "lifecycle" /\ last = "ok") => <<prevStage, Stage>> \in Trans
PriorityOnlyLifecycle == stdStored = "none"
StandardOnlyExclusion == ~exclPri
BatchLimit == (op = "exclude" /\ last = "ok") => size <= Max
RefusalFrame == last = "refused" => (stored = prevStored /\ excl = prevExcl /\ exclPri = prevPri)
StatusFromIncluded == last = "read" => shown = Worst(Included)
StaleStageHidden == ~listed => Stage = FileStage
=============================================================================
