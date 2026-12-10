---------------------------- MODULE GlueVisualJobRun ----------------------------
EXTENDS Naturals, FiniteSets
VARIABLES jobExists, inc, runs, outputs, reads, clock, nextId, last, pRuns, pOut, pReads, shown, readClock, readReg
vars == <<jobExists,inc,runs,outputs,reads,clock,nextId,last,pRuns,pOut,pReads,shown,readClock,readReg>>
Regions == {"east","tokyo"}
Cap == 2
Kinds == {"none","denied","refused","failed","succeeded","read"}
Init == /\ jobExists=FALSE /\ inc=0 /\ runs={} /\ outputs=0 /\ reads=0 /\ clock=0 /\ nextId=0
        /\ last="none" /\ pRuns={} /\ pOut=0 /\ pReads=0 /\ shown={} /\ readClock=0 /\ readReg="east"

Create == /\ ~jobExists /\ inc<2 /\ jobExists'=TRUE /\ inc'=inc+1 /\ last'="none"
          /\ UNCHANGED <<runs,outputs,reads,clock,nextId,pRuns,pOut,pReads,shown,readClock,readReg>>
Delete == /\ jobExists /\ jobExists'=FALSE /\ runs'={} /\ last'="none"
          /\ UNCHANGED <<inc,outputs,reads,clock,nextId,pRuns,pOut,pReads,shown,readClock,readReg>>
Tick == /\ clock<3 /\ clock'=clock+1 /\ last'="none"
        /\ UNCHANGED <<jobExists,inc,runs,outputs,reads,nextId,pRuns,pOut,pReads,shown,readClock,readReg>>

Snapshot == /\ pRuns'=runs /\ pOut'=outputs /\ pReads'=reads /\ UNCHANGED <<jobExists,inc,clock,shown,readClock,readReg>>

Start(reg, permitted, supported, dataOk, roleOk) ==
  /\ nextId<3
  /\ Snapshot
  /\ IF ~permitted THEN
        /\ last'="denied" /\ UNCHANGED <<runs,outputs,reads>>
     ELSE IF ~jobExists \/ ~supported THEN
        /\ last'="refused" /\ UNCHANGED <<runs,outputs,reads>>
     ELSE IF Cardinality(runs)>=Cap THEN
        /\ last'="refused" /\ UNCHANGED <<runs,outputs,reads>>
     ELSE IF dataOk /\ roleOk THEN
        /\ last'="succeeded" /\ reads'=reads+1 /\ outputs'=outputs+1
        /\ runs'=runs \cup {[id|->nextId, req|->reg, stored|->reg, jinc|->inc, at|->clock, state|->"SUCCEEDED"]}
     ELSE
        /\ last'="failed" /\ reads'=reads+1 /\ outputs'=outputs
        /\ runs'=runs \cup {[id|->nextId, req|->reg, stored|->reg, jinc|->inc, at|->clock, state|->"FAILED"]}

\* nextId advances with every admitted run, never for a refused call.
Advance == nextId'=IF last'="succeeded" \/ last'="failed" THEN nextId+1 ELSE nextId

Read(reg) == /\ last'="read" /\ readClock'=clock /\ readReg'=reg
             /\ shown'={x \in runs : x.stored=reg /\ clock - x.at <= 1}
             /\ UNCHANGED <<jobExists,inc,runs,outputs,reads,clock,nextId,pRuns,pOut,pReads>>

StartNext == \E reg \in Regions, p,s,d,r \in BOOLEAN : Start(reg,p,s,d,r) /\ Advance
Next == Create \/ Delete \/ Tick \/ StartNext \/ (\E reg \in Regions : Read(reg)) \/ UNCHANGED vars

TypeOK == /\ last \in Kinds /\ jobExists \in BOOLEAN /\ clock \in 0..3 /\ nextId \in 0..3
          /\ \A x \in runs : x.state \in {"SUCCEEDED","FAILED"} /\ x.req \in Regions
DeniedStartFrame == last="denied" => (runs=pRuns /\ outputs=pOut /\ reads=pReads)
RefusedStartFrame == last="refused" => (runs=pRuns /\ outputs=pOut /\ reads=pReads)
SuccessWritesOneObject == last="succeeded" => (outputs=pOut+1 /\ Cardinality(runs)=Cardinality(pRuns)+1)
FailedRunWritesNothing == last="failed" => (outputs=pOut /\ Cardinality(runs)=Cardinality(pRuns)+1)
RunRegion == \A x \in runs : x.stored=x.req
RunsFollowJob == \A x \in runs : jobExists /\ x.jinc=inc
HistoryCap == Cardinality(runs)<=Cap
ReadRetention == last="read" => shown={y \in runs : y.stored=readReg /\ readClock - y.at <= 1}
=============================================================================
