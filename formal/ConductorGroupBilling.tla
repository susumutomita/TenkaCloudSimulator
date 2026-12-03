----------------------- MODULE ConductorGroupBilling -----------------------
EXTENDS Integers, FiniteSets, Sequences
Teams == {1,2}
Accounts == {0,1,2}
Scenes == {"normal","payerFree","zero","empty","departed","replacement","denyGroup","foreignGroup",
           "duplicate","noPlan","abortGroup","denyFee","foreignFee","abortFee","credit","discount",
           "noFee","zeroOnly","emptyOnly","deleteFee","conflictToken","priorMonth","unsupportedRule"}
VARIABLES scene,team,phase,groups,members,reverse,charges,receipt,reply,index,daily,report,readState,captures
vars == <<scene,team,phase,groups,members,reverse,charges,receipt,reply,index,daily,report,readState,captures>>
fixed == <<scene,team>>
Peer == 3-team
Desired == IF scene="payerFree" THEN {1,2} ELSE Accounts
Inbound(a) == [m \in Accounts |-> IF m \in a THEN 1 ELSE 0]
NoResult == <<FALSE,0,0,0>>
Init == /\ scene \in Scenes /\ team \in Teams /\ phase="start"
        /\ groups=[t \in Teams |-> t=Peer] /\ members=[t \in Teams |-> IF t=Peer THEN {1,2} ELSE {}]
        /\ reverse=[t \in Teams |-> Inbound(members[t])]
        /\ charges=[t \in Teams |-> IF t=Peer THEN -12 ELSE 0] /\ receipt=FALSE /\ reply="none"
        /\ captures=[t \in Teams |-> IF t=team THEN 10 ELSE 9] /\ index=0 /\ daily= << -1,-1>> /\ report=NoResult /\ readState= <<>>
StageGroup == /\ phase="start" /\ phase'="groupPending"
              /\ UNCHANGED <<fixed,captures,groups,members,reverse,charges,receipt,reply,index,daily,report,readState>>
PublishGroup == /\ phase="groupPending" /\ phase'="groupDone"
                /\ LET ok == scene#"denyGroup" /\ scene#"foreignGroup" /\ scene#"duplicate" /\ scene#"noPlan" /\ scene#"abortGroup"
                   IN /\ groups'=[groups EXCEPT ![team]=ok]
                      /\ members'=[members EXCEPT ![team]=IF ok THEN Desired ELSE {}]
                      /\ reverse'=[reverse EXCEPT ![team]=IF ok THEN Inbound(Desired) ELSE Inbound({})]
                /\ UNCHANGED <<fixed,captures,charges,receipt,reply,index,daily,report,readState>>
StageFee == /\ phase="groupDone" /\ phase'="feePending"
            /\ UNCHANGED <<fixed,captures,groups,members,reverse,charges,receipt,reply,index,daily,report,readState>>
PublishFee == /\ phase="feePending" /\ phase'="feeDone"
              /\ LET ok == groups[team] /\ scene \notin {"noFee","zeroOnly","emptyOnly"} /\ scene#"denyFee" /\ scene#"foreignFee" /\ scene#"abortFee"
                 IN /\ charges'=[charges EXCEPT ![team]=IF ok THEN (IF scene="credit" THEN -6 ELSE 6) ELSE 0]
                    /\ receipt'=ok
              /\ UNCHANGED <<fixed,captures,groups,members,reverse,reply,index,daily,report,readState>>
Replay == /\ phase="feeDone" /\ phase'="replayed"
          /\ reply'=IF receipt /\ scene#"conflictToken" THEN "same" ELSE "refused"
          /\ UNCHANGED <<fixed,captures,groups,members,reverse,charges,receipt,index,daily,report,readState>>
Restart == /\ phase="replayed" /\ phase'="reading"
           /\ readState'= <<groups,members,reverse,charges,receipt,captures>>
           /\ UNCHANGED <<fixed,captures,groups,members,reverse,charges,receipt,reply,index,daily,report>>
\* Each observation is one immutable (owner, period, capture second, bytes, rate).
\* The first two valid observations share a day and have different prices.
SampleDay(i) == IF i<7 THEN 1 ELSE 2
Bytes(i) == IF scene \in {"zero","zeroOnly"} THEN 0 ELSE CASE i=4 -> 1 [] i=5 -> 4 [] i=7 -> 4 [] OTHER -> 16
Rate(i) == IF i=4 THEN 4 ELSE IF i=7 THEN 1 ELSE 2
KnownGeneration(i) == i#9 /\ scene#"replacement"
WholeSecond(i) == i#2 /\ i#3 /\ i#8 /\ (scene#"departed" \/ i<7)
Scan == /\ phase="reading" /\ index<captures[team] /\ index'=index+1
        /\ LET i == index+1
               eligible == 0 \in members[team] /\ i#1 /\ i#6 /\ i#10 /\ KnownGeneration(i)
                           /\ WholeSecond(i) /\ scene \notin {"empty","emptyOnly"}
           IN daily'=IF eligible THEN [daily EXCEPT ![SampleDay(i)]=Bytes(i)*Rate(i)] ELSE daily
        /\ UNCHANGED <<fixed,captures,phase,groups,members,reverse,charges,receipt,reply,report,readState>>
\* Money uses quarter units. Factors 3 and 5 represent a 25 percent discount
\* and markup of a captured base, with member fees kept separate from either.
Positive(d) == IF d<0 THEN 0 ELSE d
Calculate == /\ phase="reading" /\ index=10 /\ phase'="reported"
             /\ LET base == Positive(daily[1])+Positive(daily[2])
                    adjusted == (IF scene="discount" THEN 3 ELSE 5)*base + charges[team]
                    evidence == daily[1]>=0 \/ daily[2]>=0 \/ receipt
                    available == groups[team] /\ scene#"priorMonth" /\ scene#"unsupportedRule" /\ evidence
                IN report'=IF available THEN <<TRUE,4*base,adjusted,adjusted-4*base>> ELSE NoResult
             /\ UNCHANGED <<fixed,captures,groups,members,reverse,charges,receipt,reply,index,daily,readState>>
ReadAgain == /\ phase="reported" /\ phase'="repeat"
             /\ UNCHANGED <<fixed,captures,groups,members,reverse,charges,receipt,reply,index,daily,report,readState>>
Remove == /\ phase="repeat" /\ scene="deleteFee" /\ phase'="reread"
          /\ charges'=[charges EXCEPT ![team]=0] /\ receipt'=FALSE
          /\ readState'= <<groups,members,reverse,charges',receipt',captures>>
          /\ UNCHANGED <<fixed,captures,groups,members,reverse,reply,index,daily,report>>
AfterDelete == /\ phase="reread" /\ phase'="done"
               /\ LET b == Positive(daily[1])+Positive(daily[2]) IN report'= <<TRUE,4*b,5*b,b>>
               /\ UNCHANGED <<fixed,captures,groups,members,reverse,charges,receipt,reply,index,daily,readState>>
Next == StageGroup \/ PublishGroup \/ StageFee \/ PublishFee \/ Replay \/ Restart \/ Scan \/ Calculate \/ ReadAgain \/ Remove \/ AfterDelete
Spec == Init /\ [][Next]_vars

GroupOK == scene \notin {"denyGroup","foreignGroup","duplicate","noPlan","abortGroup"}
FeeOK == GroupOK /\ scene \notin {"denyFee","foreignFee","abortFee","noFee","zeroOnly","emptyOnly"}
FeeExpected == IF ~FeeOK \/ phase \in {"reread","done"} THEN 0 ELSE IF scene="credit" THEN -6 ELSE 6
EligibleDay == GroupOK /\ scene \notin {"payerFree","empty","emptyOnly","replacement"}
Value1 == IF scene \in {"zero","zeroOnly"} THEN 0 ELSE 8
Value2 == IF scene \in {"zero","zeroOnly"} THEN 0 ELSE 4
FirstDay == IF ~EligibleDay \/ index<4 THEN -1 ELSE IF scene \in {"zero","zeroOnly"} THEN 0 ELSE IF index=4 THEN 4 ELSE 8
SecondDay == IF ~EligibleDay \/ index<7 \/ scene="departed" THEN -1 ELSE Value2
ExpectedBase == (IF EligibleDay THEN Value1 ELSE 0)+(IF EligibleDay /\ scene#"departed" THEN Value2 ELSE 0)
TypeOK == phase \in {"start","groupPending","groupDone","feePending","feeDone","replayed","reading","reported","repeat","reread","done"} /\ index \in 0..10
StagedInvisible == /\ (phase="groupPending" => ~groups[team] /\ members[team]={})
                   /\ (phase="feePending" => charges[team]=0 /\ ~receipt)
PeerOwned == groups[Peer] /\ members[Peer]={1,2} /\ reverse[Peer]=Inbound({1,2}) /\ charges[Peer]=-12 /\ captures[Peer]=9
GroupAdmission == phase \notin {"start","groupPending"} => groups[team]=GroupOK /\ members[team]=(IF GroupOK THEN Desired ELSE {})
MembershipCoherent == \A t \in Teams : reverse[t]=Inbound(members[t])
ChargeAdmission == phase \notin {"start","groupPending","groupDone","feePending"} =>
                   charges[team]=FeeExpected /\ receipt=(FeeOK /\ phase \notin {"reread","done"})
ReplayOutcome == phase \in {"replayed","reading","reported","repeat","reread","done"} => reply=(IF FeeOK /\ scene#"conflictToken" THEN "same" ELSE "refused")
DailyObservations == daily= <<FirstDay,SecondDay>>
ReadOnly == phase \in {"reading","reported","repeat","reread","done"} => readState= <<groups,members,reverse,charges,receipt,captures>>
ResultVisible == phase \in {"reported","repeat","done"} => report[1]=(GroupOK /\ scene \notin {"priorMonth","unsupportedRule"} /\ (EligibleDay \/ FeeOK))
ExactBase == phase \in {"reported","repeat","done"} /\ report[1] => report[2]=4*ExpectedBase
ExactPrice == phase \in {"reported","repeat","done"} /\ report[1] => report[3]=(IF scene="discount" THEN 3 ELSE 5)*ExpectedBase+FeeExpected
ExactMargin == phase \in {"reported","repeat","done"} /\ report[1] => report[4]=report[3]-report[2]
=============================================================================
