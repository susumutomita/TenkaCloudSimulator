---------------------- MODULE ImageBuilderLifecycle ----------------------
EXTENDS Naturals, Sequences
CONSTANT MaxClock
VARIABLES clock, testsOn, cancelled, deleted, delRank, seen, sawTesting, output, peerHit
vars == <<clock,testsOn,cancelled,deleted,delRank,seen,sawTesting,output,peerHit>>

\* The image was created at clock 0. Its status is computed on every read from
\* the clock; nothing is written when time passes.
Stages == IF testsOn
          THEN <<"PENDING","CREATING","BUILDING","TESTING","DISTRIBUTING","INTEGRATING">>
          ELSE <<"PENDING","CREATING","BUILDING","DISTRIBUTING","INTEGRATING">>
\* Rank 99 is CANCELLED and rank 50 is AVAILABLE; ranks below 50 are the stages.
Rank == IF cancelled THEN 99 ELSE IF clock >= Len(Stages) THEN 50 ELSE clock
Name == IF cancelled THEN "CANCELLED"
        ELSE IF clock >= Len(Stages) THEN "AVAILABLE" ELSE Stages[clock + 1]
Terminal == Rank >= 50

Init == /\ clock=0 /\ testsOn \in BOOLEAN /\ cancelled=FALSE /\ deleted=FALSE
        /\ delRank=0 /\ seen=0 /\ sawTesting=FALSE /\ output="none" /\ peerHit=FALSE

Tick == /\ ~deleted /\ clock < MaxClock /\ clock'=clock+1
        /\ UNCHANGED <<testsOn,cancelled,deleted,delRank,seen,sawTesting,output,peerHit>>
Read == /\ ~deleted /\ seen'=Rank /\ sawTesting'=(sawTesting \/ Name="TESTING")
        /\ output'="none"
        /\ UNCHANGED <<clock,testsOn,cancelled,deleted,delRank,peerHit>>
Cancel == /\ ~deleted /\ ~Terminal /\ cancelled'=TRUE
          /\ UNCHANGED <<clock,testsOn,deleted,delRank,seen,sawTesting,output,peerHit>>
Delete == /\ ~deleted /\ Terminal /\ deleted'=TRUE /\ delRank'=Rank
          /\ UNCHANGED <<clock,testsOn,cancelled,seen,sawTesting,output,peerHit>>
Next == Tick \/ Read \/ Cancel \/ Delete \/ UNCHANGED vars

TypeOK == /\ clock \in 0..MaxClock /\ testsOn \in BOOLEAN /\ cancelled \in BOOLEAN
          /\ deleted \in BOOLEAN /\ seen \in 0..99 /\ output \in {"none","ami"}
StatusMonotone == ~deleted => seen <= Rank
CancelledIsFinal == cancelled => (~deleted => Name="CANCELLED")
AvailableIsFinal == seen = 50 => (~deleted => Rank = 50)
DeleteNeedsTerminal == deleted => delRank >= 50
NoOutputResources == output = "none"
TestsOffNeverTesting == ~testsOn => ~sawTesting
PeerFrame == ~peerHit
=============================================================================
