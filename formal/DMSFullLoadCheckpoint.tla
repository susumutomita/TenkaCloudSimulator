------------------------- MODULE DMSFullLoadCheckpoint -------------------------
\* One DMS full-load task over two tables of an S3 source. A start is
\* authorized first; an accepted start loads every selected table
\* (start-replication, reload-target) or only the tables the checkpoint does not
\* record as completed (resume-processing). Each table runs in its own
\* savepoint: a table that fails keeps the target as it was and is recorded as
\* an error. start-replication is accepted only for the first run, and only
\* start-replication is accepted for it.
EXTENDS Naturals
Tables == {"t1","t2"}
Kinds == {"start","resume","reload"}
VARIABLES started, starts, runs, status, state, target, src, srcAtRun,
          prevState, prevTarget, prevStatus, lastKind, lastAllowed, lastAccepted, lastTried
vars == <<started,starts,runs,status,state,target,src,srcAtRun,prevState,prevTarget,prevStatus,lastKind,lastAllowed,lastAccepted,lastTried>>

Init == /\ started=FALSE /\ starts=0 /\ runs=0 /\ status="ready"
        /\ state=[t \in Tables |-> "none"] /\ target=[t \in Tables |-> 0]
        /\ src=[t \in Tables |-> 1] /\ srcAtRun=[t \in Tables |-> 0]
        /\ prevState=state /\ prevTarget=target /\ prevStatus="ready"
        /\ lastKind="none" /\ lastAllowed=TRUE /\ lastAccepted=FALSE /\ lastTried=[t \in Tables |-> FALSE]

\* The source data of a table changes between runs (two versions).
Change(t) == /\ src'=[src EXCEPT ![t]=3-src[t]]
             /\ UNCHANGED <<started,starts,runs,status,state,target,srcAtRun,prevState,prevTarget,prevStatus,lastKind,lastAllowed,lastAccepted,lastTried>>

\* ok[t] is whether table t can be read, validated and written this run.
Start(kind, allowed, ok) ==
  LET accepted == allowed /\ (kind # "start" \/ ~started) /\ (kind = "start" \/ started)
      tried == [t \in Tables |-> accepted /\ (kind # "resume" \/ state[t] # "completed")]
      newState == [t \in Tables |-> IF tried[t] THEN (IF ok[t] THEN "completed" ELSE "error") ELSE state[t]]
      newTarget == [t \in Tables |-> IF tried[t] /\ ok[t] THEN src[t] ELSE target[t]]
  IN /\ runs < 3 /\ runs'=runs+1
     /\ prevState'=state /\ prevTarget'=target /\ prevStatus'=status
     /\ lastKind'=kind /\ lastAllowed'=allowed /\ lastAccepted'=accepted /\ lastTried'=tried /\ srcAtRun'=src
     /\ IF accepted
        THEN /\ state'=newState /\ target'=newTarget /\ started'=TRUE
             /\ starts'=IF kind="start" THEN starts+1 ELSE starts
             /\ status'=IF \E t \in Tables : newState[t]="completed" THEN "stopped" ELSE "failed"
        ELSE UNCHANGED <<state,target,started,starts,status>>
     /\ UNCHANGED src

Next == \/ \E t \in Tables : Change(t)
        \/ \E k \in Kinds, a \in BOOLEAN, o \in [Tables -> BOOLEAN] : Start(k, a, o)
        \/ UNCHANGED vars

TypeOK == /\ started \in BOOLEAN /\ starts \in 0..3 /\ runs \in 0..3
          /\ status \in {"ready","stopped","failed"}
          /\ state \in [Tables -> {"none","completed","error"}]
          /\ target \in [Tables -> 0..2] /\ src \in [Tables -> 1..2]

\* A refused start (IAM denial or a repeated start-replication) changes nothing.
RefusedChangesNothing == ~lastAccepted => (state=prevState /\ target=prevTarget /\ status=prevStatus)
DeniedNeverRuns == ~lastAllowed => ~lastAccepted
\* start-replication is accepted only for the first run.
StartOnce == starts <= 1
\* The first accepted run of a task is a start-replication.
FirstRunStarts == (lastAccepted /\ prevStatus = "ready") => lastKind = "start"
\* A table that errored keeps the target exactly as before the run.
ErrorKeepsTarget == \A t \in Tables : (lastTried[t] /\ state[t]="error") => target[t]=prevTarget[t]
\* A table completed in this run holds the source data read by this run.
CompletedHoldsSource == \A t \in Tables : (lastTried[t] /\ state[t]="completed") => target[t]=srcAtRun[t]
\* resume-processing never reloads a table the checkpoint recorded as completed.
ResumeSkipsCompleted == (lastAccepted /\ lastKind="resume") =>
                          \A t \in Tables : prevState[t]="completed" => (~lastTried[t] /\ target[t]=prevTarget[t] /\ state[t]="completed")
\* reload-target and start-replication load every selected table.
FullRunTriesAll == (lastAccepted /\ lastKind # "resume") => \A t \in Tables : lastTried[t]
\* The task fails only when no table is completed, and stops otherwise.
StatusMatchesCheckpoint == /\ status="failed" => \A t \in Tables : state[t] # "completed"
                           /\ status="stopped" => \E t \in Tables : state[t]="completed"
=============================================================================
