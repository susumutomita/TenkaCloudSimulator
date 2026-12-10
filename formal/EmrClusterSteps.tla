---------------------------- MODULE EmrClusterSteps ----------------------------
EXTENDS Naturals
\* Amazon EMR clusters and S3DistCp steps: one SQLite store, two Regions with one
\* cluster each (two clusters in total) and two ordered steps per cluster, a logical clock. A step is run
\* by the first request after it is due; there is no background worker.
Clusters == {"a1","b1"}
Region(c) == IF c = "a1" THEN "r1" ELSE "r2"
Steps == Clusters \X {1,2}
Owner(s) == s[1]
Index(s) == s[2]
Horizon == 2
VARIABLES clock, cl, keep, cc, autoT, st, cr, sc, runs, copied, ranIn, ranTerm
vars == <<clock,cl,keep,cc,autoT,st,cr,sc,runs,copied,ranIn,ranTerm>>

Init == /\ clock=0 /\ cl=[c \in Clusters |-> "none"] /\ keep=[c \in Clusters |-> FALSE]
        /\ cc=[c \in Clusters |-> 0] /\ autoT=[c \in Clusters |-> FALSE]
        /\ st=[s \in Steps |-> "none"] /\ cr=[s \in Steps |-> FALSE] /\ sc=[s \in Steps |-> 0]
        /\ runs=[s \in Steps |-> 0] /\ copied=[s \in Steps |-> 0]
        /\ ranIn=[s \in Steps |-> "none"] /\ ranTerm=[s \in Steps |-> FALSE]

Ready(c) == cl[c]="live" /\ clock >= cc[c]+1
PendingLive(s) == st[s]="pending" /\ ~cr[s]
EarlierPending(s) == \E t \in Steps : Owner(t)=Owner(s) /\ Index(t) < Index(s) /\ PendingLive(t)

RunCluster(c, k) == /\ cl[c]="none" /\ cl'=[cl EXCEPT ![c]="live"] /\ keep'=[keep EXCEPT ![c]=k]
                    /\ cc'=[cc EXCEPT ![c]=clock]
                    /\ UNCHANGED <<clock,autoT,st,cr,sc,runs,copied,ranIn,ranTerm>>

AddStep(s) == /\ cl[Owner(s)]="live" /\ st[s]="none" /\ (Index(s)=1 \/ st[<<Owner(s),1>>] # "none")
              /\ st'=[st EXCEPT ![s]="pending"] /\ sc'=[sc EXCEPT ![s]=clock]
              /\ UNCHANGED <<clock,cl,keep,cc,autoT,cr,runs,copied,ranIn,ranTerm>>

Tick == /\ clock < Horizon /\ clock'=clock+1
        /\ UNCHANGED <<cl,keep,cc,autoT,st,cr,sc,runs,copied,ranIn,ranTerm>>

\* The executor reads the cluster c named by the step's owner id.
RunDueStep(s, c, ok) ==
  /\ c = Owner(s)
  /\ st[s]="pending"
  /\ ~cr[s]
  /\ Ready(c) /\ clock >= sc[s]+1
  /\ ~EarlierPending(s)
  /\ runs'=[runs EXCEPT ![s]=runs[s]+1]
  /\ ranIn'=[ranIn EXCEPT ![s]=c]
  /\ ranTerm'=[ranTerm EXCEPT ![s]=(cl[c]="term")]
  /\ st'=[st EXCEPT ![s]=IF ok THEN "completed" ELSE "failed"]
  /\ copied'=[copied EXCEPT ![s]=IF ok THEN 1 ELSE 0]
  /\ UNCHANGED <<clock,cl,keep,cc,autoT,cr,sc>>

CancelStep(s) == /\ PendingLive(s) /\ cr'=[cr EXCEPT ![s]=TRUE]
                 /\ UNCHANGED <<clock,cl,keep,cc,autoT,st,sc,runs,copied,ranIn,ranTerm>>

\* Pending steps of a terminated cluster read as CANCELLED; no step row changes.
Terminate(c) == /\ cl[c]="live" /\ cl'=[cl EXCEPT ![c]="term"]
                /\ UNCHANGED <<clock,keep,cc,autoT,st,cr,sc,runs,copied,ranIn,ranTerm>>

AutoTerminate(c) == /\ cl[c]="live" /\ clock >= cc[c]+1 /\ ~keep[c]
                    /\ \A s \in Steps : Owner(s)=c => ~PendingLive(s)
                    /\ cl'=[cl EXCEPT ![c]="term"] /\ autoT'=[autoT EXCEPT ![c]=TRUE]
                    /\ UNCHANGED <<clock,keep,cc,st,cr,sc,runs,copied,ranIn,ranTerm>>

Next == Tick \/ (\E c \in Clusters, k \in BOOLEAN : RunCluster(c,k))
        \/ (\E s \in Steps : AddStep(s) \/ CancelStep(s))
        \/ (\E s \in Steps, c \in Clusters, ok \in BOOLEAN : RunDueStep(s,c,ok))
        \/ (\E c \in Clusters : Terminate(c) \/ AutoTerminate(c))
        \/ UNCHANGED vars

TypeOK == /\ clock \in 0..Horizon /\ cl \in [Clusters -> {"none","live","term"}]
          /\ st \in [Steps -> {"none","pending","completed","failed"}]
          /\ runs \in [Steps -> 0..2] /\ copied \in [Steps -> {0,1}]
StepRunsOnce == \A s \in Steps : runs[s] <= 1
FifoOrder == \A s \in Steps : (Index(s)=2 /\ runs[s] > 0) => ~PendingLive(<<Owner(s),1>>)
NoRunAfterCancel == \A s \in Steps : cr[s] => runs[s]=0
RegionIsolation == \A s \in Steps : ranIn[s] # "none" => Region(ranIn[s]) = Region(Owner(s))
FailedStepWritesNothing == \A s \in Steps : (st[s]="failed" => copied[s]=0) /\ (st[s]="completed" => copied[s]=1)
KeptAliveNeverAutoTerminates == \A c \in Clusters : autoT[c] => ~keep[c]
TerminatedIsFinal == \A s \in Steps : ~ranTerm[s]
=============================================================================
