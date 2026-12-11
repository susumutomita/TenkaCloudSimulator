--------------------------- MODULE BraketQuantumTasks ---------------------------
EXTENDS Naturals, FiniteSets
VARIABLES steps, tasks, results, runs, nextId, last, pTasks, pResults, pRuns
vars == <<steps,tasks,results,runs,nextId,last,pTasks,pResults,pRuns>>
Regions == {"east","tokyo"}
Served == {"east"}
Devices == {"SV1","DM1"}
Cap == 2
Steps == 5
Kinds == {"none","denied","refused","created","conflict"}
Init == /\ steps=0 /\ tasks={} /\ results={} /\ runs=0 /\ nextId=0 /\ last="none"
        /\ pTasks={} /\ pResults={} /\ pRuns=0

\* Every action is one request; the bound keeps the counters finite.
Snapshot == /\ steps<Steps /\ steps'=steps+1 /\ pTasks'=tasks /\ pResults'=results /\ pRuns'=runs

\* CreateQuantumTask: authorization (device and task ARN, TagResource with
\* tags) comes first; the program, device, Region and cap are checked before
\* anything is simulated; the result file and the task are stored together,
\* and a refused result write stores neither.
Create(r, d, permitted, valid, bucketOk) ==
  /\ Snapshot
  /\ IF ~permitted THEN
        /\ last'="denied" /\ UNCHANGED <<tasks,results,runs,nextId>>
     ELSE IF ~valid \/ d # "SV1" \/ r \notin Served \/ Cardinality(tasks) >= Cap THEN
        /\ last'="refused" /\ UNCHANGED <<tasks,results,runs,nextId>>
     ELSE
        /\ runs'=runs+1
        /\ IF bucketOk THEN
              /\ tasks'=tasks \cup {[id|->nextId, region|->r, device|->d, permitted|->permitted]}
              /\ results'=results \cup {nextId}
              /\ nextId'=nextId+1 /\ last'="created"
           ELSE
              /\ last'="refused" /\ UNCHANGED <<tasks,results,nextId>>

\* CancelQuantumTask on a finished task changes nothing.
Cancel(t) == /\ t \in tasks /\ Snapshot /\ last'="conflict"
             /\ UNCHANGED <<tasks,results,runs,nextId>>

Next == \/ \E r \in Regions, d \in Devices, p,v,b \in BOOLEAN : Create(r,d,p,v,b)
        \/ \E t \in tasks : Cancel(t)
        \/ UNCHANGED vars

TypeOK == /\ last \in Kinds /\ steps \in 0..Steps /\ nextId \in 0..Steps /\ runs \in 0..Steps
          /\ \A t \in tasks : t.region \in Regions /\ t.device \in Devices
DeniedCreateFrame == last="denied" => (tasks=pTasks /\ results=pResults /\ runs=pRuns)
RefusedCreateFrame == last="refused" => (tasks=pTasks /\ results=pResults)
CreatedWritesOneResult == last="created" => (Cardinality(results)=Cardinality(pResults)+1 /\ Cardinality(tasks)=Cardinality(pTasks)+1)
EveryTaskHasResult == \A t \in tasks : t.id \in results
TasksOnServedSV1 == \A t \in tasks : t.device="SV1" /\ t.region \in Served
TasksAuthorized == \A t \in tasks : t.permitted
CancelChangesNothing == last="conflict" => (tasks=pTasks /\ results=pResults)
TaskCap == Cardinality(tasks) <= Cap
=================================================================================
