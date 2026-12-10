---------------------------- MODULE GlueVisualJobRun ----------------------------
EXTENDS Naturals, FiniteSets
VARIABLES jobExists, inc, runs, outputs, reads, lookups, nextId, last, pRuns, pOut, pReads, pLookups, pJob
vars == <<jobExists,inc,runs,outputs,reads,lookups,nextId,last,pRuns,pOut,pReads,pLookups,pJob>>
Cap == 2
Kinds == {"none","denied","refused","failed","succeeded","createDenied"}
Init == /\ jobExists=FALSE /\ inc=0 /\ runs={} /\ outputs=0 /\ reads=0 /\ lookups=0 /\ nextId=0
        /\ last="none" /\ pRuns={} /\ pOut=0 /\ pReads=0 /\ pLookups=0 /\ pJob = <<FALSE,0>>

\* CreateJob needs iam:PassRole on the job's role before anything is stored.
Create(passOk) ==
  /\ pJob' = <<jobExists,inc>>
  /\ IF passOk THEN /\ ~jobExists /\ inc<2 /\ jobExists'=TRUE /\ inc'=inc+1 /\ last'="none"
               ELSE /\ last'="createDenied" /\ UNCHANGED <<jobExists,inc>>
  /\ UNCHANGED <<runs,outputs,reads,lookups,nextId,pRuns,pOut,pReads,pLookups>>
Delete == /\ jobExists /\ jobExists'=FALSE /\ runs'={} /\ last'="none"
          /\ UNCHANGED <<inc,outputs,reads,lookups,nextId,pRuns,pOut,pReads,pLookups,pJob>>

Snapshot == /\ pRuns'=runs /\ pOut'=outputs /\ pReads'=reads /\ pLookups'=lookups /\ UNCHANGED <<jobExists,inc,pJob>>

Start(permitted, supported, dataOk, roleOk) ==
  /\ nextId<3 /\ lookups<3 /\ reads<3 /\ outputs<3
  /\ Snapshot
  /\ IF ~permitted THEN
        /\ last'="denied" /\ UNCHANGED <<runs,outputs,reads,lookups>>
     ELSE IF ~jobExists \/ ~supported THEN
        /\ last'="refused" /\ lookups'=lookups+1 /\ UNCHANGED <<runs,outputs,reads>>
     ELSE IF Cardinality(runs)>=Cap THEN
        /\ last'="refused" /\ lookups'=lookups+1 /\ UNCHANGED <<runs,outputs,reads>>
     ELSE IF dataOk /\ roleOk THEN
        /\ last'="succeeded" /\ lookups'=lookups+1 /\ reads'=reads+1 /\ outputs'=outputs+1
        /\ runs'=runs \cup {[id|->nextId, jinc|->inc, state|->"SUCCEEDED"]}
     ELSE
        /\ last'="failed" /\ lookups'=lookups+1 /\ reads'=reads+1 /\ outputs'=outputs
        /\ runs'=runs \cup {[id|->nextId, jinc|->inc, state|->"FAILED"]}

\* nextId advances with every admitted run, never for a refused call.
Advance == nextId'=IF last'="succeeded" \/ last'="failed" THEN nextId+1 ELSE nextId

Next == (\E p \in BOOLEAN : Create(p)) \/ Delete
        \/ (\E p,s,d,r \in BOOLEAN : Start(p,s,d,r) /\ Advance) \/ UNCHANGED vars

TypeOK == /\ last \in Kinds /\ jobExists \in BOOLEAN /\ nextId \in 0..3
          /\ \A x \in runs : x.state \in {"SUCCEEDED","FAILED"}
DeniedStartFrame == last="denied" => (runs=pRuns /\ outputs=pOut /\ reads=pReads)
DeniedNoLookup == last="denied" => lookups=pLookups
RefusedStartFrame == last="refused" => (runs=pRuns /\ outputs=pOut /\ reads=pReads)
SuccessWritesOneObject == last="succeeded" => (outputs=pOut+1 /\ Cardinality(runs)=Cardinality(pRuns)+1)
FailedRunWritesNothing == last="failed" => (outputs=pOut /\ Cardinality(runs)=Cardinality(pRuns)+1)
RunsFollowJob == \A x \in runs : jobExists /\ x.jinc=inc
HistoryCap == Cardinality(runs)<=Cap
CreateNeedsPassRole == last="createDenied" => <<jobExists,inc>> = pJob
=============================================================================
