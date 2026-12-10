---------------------- MODULE ImageBuilderLifecycle ----------------------
EXTENDS Naturals, Sequences
CONSTANT MaxClock
VARIABLES clock, testsOn, cancelled, deleted, delRank, seen, sawTesting,
          selfCancelAsked, selfDeleteAsked, peerCancelled, peerDeleted, peerCancelAsked, peerDeleteAsked
vars == <<clock,testsOn,cancelled,deleted,delRank,seen,sawTesting,
          selfCancelAsked,selfDeleteAsked,peerCancelled,peerDeleted,peerCancelAsked,peerDeleteAsked>>

\* The image was created at clock 0. Its status is computed on every read from
\* the clock; nothing is written when time passes. The peer is an image of
\* another Region: only requests addressed to it may change it.
Stages == IF testsOn
          THEN <<"PENDING","CREATING","BUILDING","TESTING","DISTRIBUTING","INTEGRATING">>
          ELSE <<"PENDING","CREATING","BUILDING","DISTRIBUTING","INTEGRATING">>
\* Rank 99 is CANCELLED and rank 50 is AVAILABLE; ranks below 50 are the stages.
Rank == IF cancelled THEN 99 ELSE IF clock >= Len(Stages) THEN 50 ELSE clock
Name == IF cancelled THEN "CANCELLED"
        ELSE IF clock >= Len(Stages) THEN "AVAILABLE" ELSE Stages[clock + 1]
Terminal == Rank >= 50

Init == /\ clock=0 /\ testsOn \in BOOLEAN /\ cancelled=FALSE /\ deleted=FALSE
        /\ delRank=0 /\ seen=0 /\ sawTesting=FALSE
        /\ selfCancelAsked=FALSE /\ selfDeleteAsked=FALSE
        /\ peerCancelled=FALSE /\ peerDeleted=FALSE /\ peerCancelAsked=FALSE /\ peerDeleteAsked=FALSE

Tick == /\ ~deleted /\ clock < MaxClock /\ clock'=clock+1
        /\ UNCHANGED <<testsOn,cancelled,deleted,delRank,seen,sawTesting,selfCancelAsked,selfDeleteAsked,peerCancelled,peerDeleted,peerCancelAsked,peerDeleteAsked>>
Read == /\ ~deleted /\ seen'=Rank /\ sawTesting'=(sawTesting \/ Name="TESTING")
        /\ UNCHANGED <<clock,testsOn,cancelled,deleted,delRank,selfCancelAsked,selfDeleteAsked,peerCancelled,peerDeleted,peerCancelAsked,peerDeleteAsked>>
Cancel == /\ ~deleted /\ ~Terminal /\ cancelled'=TRUE /\ selfCancelAsked'=TRUE
          /\ UNCHANGED <<clock,testsOn,deleted,delRank,seen,sawTesting,selfDeleteAsked,peerCancelled,peerDeleted,peerCancelAsked,peerDeleteAsked>>
Delete == /\ ~deleted /\ Terminal /\ deleted'=TRUE /\ delRank'=Rank /\ selfDeleteAsked'=TRUE
          /\ UNCHANGED <<clock,testsOn,cancelled,seen,sawTesting,selfCancelAsked,peerCancelled,peerDeleted,peerCancelAsked,peerDeleteAsked>>
CancelPeer == /\ ~peerDeleted /\ ~peerCancelled /\ peerCancelled'=TRUE /\ peerCancelAsked'=TRUE
              /\ UNCHANGED <<clock,testsOn,cancelled,deleted,delRank,seen,sawTesting,selfCancelAsked,selfDeleteAsked,peerDeleted,peerDeleteAsked>>
DeletePeer == /\ ~peerDeleted /\ peerDeleted'=TRUE /\ peerDeleteAsked'=TRUE
              /\ UNCHANGED <<clock,testsOn,cancelled,deleted,delRank,seen,sawTesting,selfCancelAsked,selfDeleteAsked,peerCancelled,peerCancelAsked>>
Next == Tick \/ Read \/ Cancel \/ Delete \/ CancelPeer \/ DeletePeer \/ UNCHANGED vars

TypeOK == /\ clock \in 0..MaxClock /\ testsOn \in BOOLEAN /\ cancelled \in BOOLEAN
          /\ deleted \in BOOLEAN /\ seen \in 0..99
StatusMonotone == ~deleted => seen <= Rank
CancelledIsFinal == cancelled => (~deleted => Name="CANCELLED")
AvailableIsFinal == seen = 50 => (~deleted => Rank = 50)
DeleteNeedsTerminal == deleted => delRank >= 50
TestsOffNeverTesting == ~testsOn => ~sawTesting
\* A cancel or delete changes only the image it addressed, in either Region.
PeerFrame == /\ cancelled = selfCancelAsked /\ deleted = selfDeleteAsked
             /\ peerCancelled = peerCancelAsked /\ peerDeleted = peerDeleteAsked
=============================================================================
