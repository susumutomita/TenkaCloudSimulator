-------------------- MODULE OrganizationsMembership --------------------
EXTENDS Naturals, Sequences
Teams == {1,2}
Empty == [org |-> FALSE, unit |-> FALSE, receipt |-> 0, generation |-> 0, parent |-> 0, events |-> <<>>, links |-> 0]
VARIABLES step, records, refused, peer
vars == <<step,records,refused,peer>>
Init == /\ step=[t \in Teams |-> 0] /\ records=[t \in Teams |-> Empty]
        /\ refused=TRUE /\ peer=TRUE
Advance(k,t,r) ==
 CASE k=0 -> [r EXCEPT !.org=TRUE]
 [] k=1 -> [r EXCEPT !.unit=TRUE]
 [] k=2 -> [r EXCEPT !.receipt=1]
 [] k=3 -> [r EXCEPT !.receipt=2, !.generation=t, !.parent=1, !.events= <<1>>, !.links=1]
 [] k=4 -> [r EXCEPT !.parent=2, !.events=Append(@,2)]
 [] k=5 -> [r EXCEPT !.parent=0, !.events=Append(@,3), !.links=0]
 [] k=6 -> [r EXCEPT !.unit=FALSE]
 [] k=7 -> [r EXCEPT !.org=FALSE, !.receipt=0]
Commit(t,authorized,source,storeOK) ==
 LET k == step[t]
     permit == authorized /\ source /\ storeOK
     updated == IF permit THEN [records EXCEPT ![t]=Advance(k,t,@)] ELSE records
 IN /\ k<8 /\ records'=updated
    /\ step'=IF permit THEN [step EXCEPT ![t]=@+1] ELSE step
    /\ refused'=(IF authorized /\ source /\ storeOK THEN TRUE ELSE updated=records)
    /\ peer'= (\A other \in Teams\{t}: updated[other]=records[other])
AttachSecond(t) == /\ step[t] \in 4..5 /\ records[t].links=1
                   /\ records'=[records EXCEPT ![t].links=2]
                   /\ UNCHANGED <<step,refused,peer>>
Next == (\E t \in Teams: AttachSecond(t)) \/ (\E t \in Teams, a,s,c \in BOOLEAN: Commit(t,a,s,c)) \/ ((\A t \in Teams: step[t]=8) /\ UNCHANGED vars)
TypeOK == /\ step \in [Teams -> 0..8] /\ refused \in BOOLEAN /\ peer \in BOOLEAN
RefusalAtomic == refused
OtherTeamPreserved == peer
ActualDirectory == \A t \in Teams: /\ records[t].org=(step[t] \in 1..7)
                                   /\ records[t].unit=(step[t] \in 2..6)
CreationReceipt == \A t \in Teams: records[t].receipt=(CASE step[t]=3 -> 1 [] step[t] \in 4..7 -> 2 [] OTHER -> 0)
NativeGeneration == \A t \in Teams: records[t].generation=(IF step[t]>=4 THEN t ELSE 0)
OneCorrectParent == \A t \in Teams: records[t].parent=(CASE step[t]=4 -> 1 [] step[t]=5 -> 2 [] OTHER -> 0)
NoOrphanAttachments == \A t \in Teams: IF step[t] \in 4..5 THEN records[t].links \in 1..2 ELSE records[t].links=0
MembershipHistory == \A t \in Teams: records[t].events=(CASE step[t]<4 -> <<>> [] step[t]=4 -> <<1>> [] step[t]=5 -> <<1,2>> [] OTHER -> <<1,2,3>>)
====
