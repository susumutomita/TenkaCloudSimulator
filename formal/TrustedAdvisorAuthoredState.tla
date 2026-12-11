--------------------- MODULE TrustedAdvisorAuthoredState ---------------------
\* The caller-authored state of Trusted Advisor over operator-supplied data:
\* lifecycle stages of recommendations and exclusions of resources. Checks and
\* recommendations are fixed by the operator file; only lifecycle and
\* exclusion requests write, and a restart may change or drop the file.
EXTENDS Naturals, FiniteSets
VARIABLES stage, excl, loaded, listed, prevStage, prevExcl, op, last, shownStage, shownStatus, size
vars == <<stage, excl, loaded, listed, prevStage, prevExcl, op, last, shownStage, shownStatus, size>>

Kinds == {"priority", "standard"}
Stages == {"pending", "progress", "dismissed", "resolved"}
\* The console actions of the Trusted Advisor Priority user guide.
Trans == {<<"pending", "progress">>, <<"pending", "dismissed">>, <<"pending", "resolved">>,
          <<"progress", "dismissed">>, <<"progress", "resolved">>, <<"dismissed", "progress">>}
StdRes == {"r1", "r2", "r3"}          \* resources of the standard recommendation
AllRes == StdRes \cup {"p1"}          \* p1 belongs to the priority recommendation
Status == [r1 |-> "error", r2 |-> "warning", r3 |-> "ok", p1 |-> "warning"]
Max == 2   \* the entry limit of one batch (25 in the implementation)
FileStage == "pending"
Visible == loaded /\ listed
\* The stage a read reports: a stored stage only while the file lists the recommendation.
Effective == IF Visible /\ stage["priority"] # "none" THEN stage["priority"] ELSE FileStage
Worst(S) == IF \E r \in S : Status[r] = "error" THEN "error"
            ELSE IF \E r \in S : Status[r] = "warning" THEN "warning" ELSE "ok"
Included == {r \in StdRes : ~excl[r]}

Init == /\ stage = [k \in Kinds |-> "none"] /\ excl = [r \in AllRes |-> FALSE]
        /\ loaded = TRUE /\ listed = TRUE /\ prevStage = stage /\ prevExcl = excl
        /\ op = "none" /\ last = "none" /\ shownStage = "none" /\ shownStatus = "none" /\ size = 0

Snapshot == prevStage' = stage /\ prevExcl' = excl

\* A successful write removes the stage of a recommendation that a loaded
\* file no longer lists; without a loaded file nothing is removed.
Pruned(s) == IF loaded /\ ~listed THEN [s EXCEPT !["priority"] = "none"] ELSE s

Lifecycle(kind, to, allowed, valid) ==
  /\ Snapshot /\ op' = "lifecycle" /\ size' = 0
  /\ LET from == IF kind = "priority" THEN Effective ELSE FileStage IN
     IF allowed /\ valid /\ Visible /\ kind = "priority" /\ <<from, to>> \in Trans
       THEN /\ stage' = Pruned([stage EXCEPT ![kind] = to]) /\ last' = "ok"
       ELSE /\ last' = "refused" /\ UNCHANGED stage
  /\ UNCHANGED <<excl, loaded, listed, shownStage, shownStatus>>

\* An entry for a priority resource is answered with a per-entry error and
\* not stored; an entry the file does not list (or no file) is a 404 entry.
Exclude(batch, flag, allowed) ==
  /\ Snapshot /\ op' = "exclude" /\ size' = Cardinality(batch)
  /\ IF allowed /\ Cardinality(batch) <= Max
       THEN /\ excl' = [r \in AllRes |-> IF r \in batch /\ r \in StdRes /\ loaded THEN flag ELSE excl[r]]
            /\ stage' = Pruned(stage)
            /\ last' = "ok"
       ELSE /\ last' = "refused" /\ UNCHANGED <<excl, stage>>
  /\ UNCHANGED <<loaded, listed, shownStage, shownStatus>>

Read == /\ shownStage' = Effective /\ shownStatus' = Worst(Included) /\ op' = "read" /\ last' = "read"
        /\ UNCHANGED <<stage, excl, loaded, listed, prevStage, prevExcl, size>>

Restart(file, l) == /\ loaded' = file /\ listed' = (file /\ l) /\ op' = "restart" /\ last' = "none"
                    /\ UNCHANGED <<stage, excl, prevStage, prevExcl, shownStage, shownStatus, size>>

Next == \/ \E k \in Kinds, to \in Stages, a, v \in BOOLEAN : Lifecycle(k, to, a, v)
        \/ \E b \in SUBSET AllRes, f, a \in BOOLEAN : Exclude(b, f, a)
        \/ Read
        \/ \E f, l \in BOOLEAN : Restart(f, l)

TypeOK == /\ stage \in [Kinds -> Stages \cup {"none"}] /\ excl \in [AllRes -> BOOLEAN]
          /\ loaded \in BOOLEAN /\ listed \in BOOLEAN
          /\ last \in {"none", "ok", "refused", "read"} /\ size \in 0..4
DocumentedTransitions == (op = "lifecycle" /\ last = "ok" /\ prevStage["priority"] # stage["priority"]) =>
    <<IF prevStage["priority"] = "none" THEN FileStage ELSE prevStage["priority"], stage["priority"]>> \in Trans
PriorityOnlyLifecycle == stage["standard"] = "none"
StandardOnlyExclusion == ~excl["p1"]
BatchLimit == (op = "exclude" /\ last = "ok") => size <= Max
RefusalFrame == last = "refused" => (stage = prevStage /\ excl = prevExcl)
StatusFromIncluded == last = "read" => shownStatus = Worst(Included)
StaleStageHidden == (last = "read" /\ ~Visible) => shownStage = FileStage
NoPruneWithoutFile == (last = "ok" /\ ~loaded) => stage = prevStage
=============================================================================
