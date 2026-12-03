---------------------- MODULE ConductorPricingMembership ----------------------
EXTENDS Naturals, FiniteSets
Teams == {1,2}
Rules == {1,2}
Ops == {"create","attach","detach","delete"}
Modes == {"ok","noPlan","noRule","missingRule","duplicate","wrongStart","abort","foreign"}
VARIABLES team,op,mode,initial,phase,plans,forward,reverse,sizes,counts,receipts,same,reply
vars == <<team,op,mode,initial,phase,plans,forward,reverse,sizes,counts,receipts,same,reply>>
fixed == <<team,op,mode,initial>>
Peer == 3-team
OtherPlan == {1}
RuleCounts(members) == [r \in Rules |-> Cardinality({p \in {1,2} : IF p=1 THEN r \in members ELSE r \in OtherPlan})]
Reverse(members) == [r \in Rules |-> {p \in {1,2} : IF p=1 THEN r \in members ELSE r \in OtherPlan}]
StartPlan == op#"create"
InitialPlans == [t \in Teams |-> IF t=team THEN StartPlan ELSE TRUE]
InitialEdges == [t \in Teams |-> IF t=team THEN initial ELSE {2}]
InitialReceipts == [t \in Teams |-> IF t=team THEN 0 ELSE 2]
InitialReverse == [t \in Teams |-> Reverse(InitialEdges[t])]
InitialSizes == [t \in Teams |-> Cardinality(InitialEdges[t])]
InitialCounts == [t \in Teams |-> RuleCounts(InitialEdges[t])]
NewEdges == IF op \in {"create","attach"} THEN Rules ELSE {}
ValidStart == CASE op="create" -> ~StartPlan
                 [] op="attach" -> initial={}
                 [] op="detach" -> initial=Rules
                 [] OTHER -> TRUE
Init == /\ team \in Teams /\ op \in Ops /\ mode \in Modes
        /\ initial \in SUBSET Rules /\ (op="create" => initial={})
        /\ (mode="wrongStart" => op \in {"attach","detach"} /\ ~ValidStart)
        /\ (mode \in {"noRule","missingRule","duplicate"} => op#"delete")
        /\ (mode="noPlan" => op#"create")
        /\ phase="ready" /\ plans=InitialPlans /\ forward=InitialEdges /\ reverse=InitialReverse
        /\ sizes=InitialSizes /\ counts=InitialCounts /\ receipts=InitialReceipts /\ same=TRUE /\ reply=0
Stage == /\ phase="ready" /\ phase'="staged"
         /\ UNCHANGED <<fixed,plans,forward,reverse,sizes,counts,receipts,same,reply>>
Finish == /\ phase="staged" /\ phase'="done"
          /\ LET ok == mode # "noPlan" /\ mode # "noRule" /\ mode # "foreign" /\ mode # "missingRule"
                         /\ mode # "duplicate" /\ mode # "abort" /\ ValidStart
             IN /\ plans'=IF ok THEN [plans EXCEPT ![team]=(op#"delete")] ELSE plans
                /\ forward'=IF ok THEN [forward EXCEPT ![team]=NewEdges] ELSE forward
                /\ reverse'=IF ok THEN [reverse EXCEPT ![team]=Reverse(NewEdges)] ELSE reverse
                /\ sizes'=IF ok THEN [sizes EXCEPT ![team]=Cardinality(NewEdges)] ELSE sizes
                /\ counts'=IF ok THEN [counts EXCEPT ![team]=RuleCounts(NewEdges)] ELSE counts
                /\ receipts'=IF ok /\ op="create" THEN [receipts EXCEPT ![team]=1] ELSE receipts
          /\ UNCHANGED <<fixed,same,reply>>
Restart == /\ phase="done" /\ phase'="reopened"
           /\ UNCHANGED <<fixed,plans,forward,reverse,sizes,counts,receipts,same,reply>>
Replay == /\ phase="reopened" /\ phase'="replayed" /\ same' \in BOOLEAN
          /\ reply'=IF receipts[team]=1 /\ same' THEN 1 ELSE 0
          /\ UNCHANGED <<fixed,plans,forward,reverse,sizes,counts,receipts>>
Next == Stage \/ Finish \/ Restart \/ Replay
Spec == Init /\ [][Next]_vars

Published == phase \in {"done","reopened","replayed"}
Admitted == mode="ok" /\ ValidStart
Desired == IF ~Admitted THEN initial ELSE IF op \in {"create","attach"} THEN Rules ELSE {}
TypeOK == /\ plans \in [Teams -> BOOLEAN] /\ forward \in [Teams -> SUBSET Rules]
          /\ reverse \in [Teams -> [Rules -> SUBSET {1,2}]]
          /\ sizes \in [Teams -> 0..3] /\ counts \in [Teams -> [Rules -> 0..3]]
          /\ receipts \in [Teams -> 0..3] /\ reply \in 0..3
StagedInvisible == phase="staged" => plans=InitialPlans /\ forward=InitialEdges /\ reverse=InitialReverse
                    /\ sizes=InitialSizes /\ counts=InitialCounts /\ receipts=InitialReceipts
PeerOwned == plans[Peer] /\ forward[Peer]={2} /\ reverse[Peer]=InitialReverse[Peer]
             /\ sizes[Peer]=1 /\ counts[Peer]=InitialCounts[Peer] /\ receipts[Peer]=2
Admission == Published => plans[team]=(IF Admitted THEN op#"delete" ELSE StartPlan) /\ forward[team]=Desired
ReverseCoherent == Published => \A r \in Rules:
    /\ (1 \in reverse[team][r]) = (r \in Desired)
    /\ (2 \in reverse[team][r]) = (r=1)
CountsCoherent == Published => sizes[team]=Cardinality(Desired) /\ \A r \in Rules: counts[team][r]=Cardinality(reverse[team][r])
CreateReceipt == Published => receipts[team]=(IF op="create" /\ Admitted THEN 1 ELSE 0)
ReplayReply == phase="replayed" => reply=(IF op="create" /\ Admitted /\ same THEN 1 ELSE 0)
=============================================================================
