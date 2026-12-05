------------------------ MODULE WellArchitectedMilestones ------------------------
EXTENDS Naturals, Sequences
\* Two independent teams each perform the same finite workflow. A local commit
\* or caller denial may be interposed at any stage and retried. A snapshot has
\* workload metadata, a lens generation, the selected answer, notes and risk.
Teams == {1, 2}
Answer(c,n) == [choice |-> c, notes |-> n, risk |-> CASE c="both" -> "NONE" [] c="some" -> "MEDIUM" [] c="no" -> "HIGH" [] OTHER -> "UNANSWERED"]
Blank == Answer("empty",0)
Empty == [lens |-> "none", work |-> FALSE, attached |-> FALSE, metadata |-> 0, answer |-> Blank, saved |-> Blank, marks |-> <<>>]
Mark(x) == [metadata |-> x.metadata, version |-> x.lens, answer |-> x.answer]
First == [metadata |-> 0, version |-> "v1", answer |-> [choice |-> "no", notes |-> 1, risk |-> "HIGH"]]
Second == [metadata |-> 1, version |-> "v1", answer |-> [choice |-> "both", notes |-> 2, risk |-> "NONE"]]
Progress(k,x) ==
 CASE k=0 -> [x EXCEPT !.lens="draft"]
 [] k=1 -> [x EXCEPT !.work=TRUE]
 [] k=2 -> [x EXCEPT !.lens="v1"]
 [] k=3 -> [x EXCEPT !.attached=TRUE]
 [] k=4 -> [x EXCEPT !.answer=Answer("no",1)]
 [] k=5 -> [x EXCEPT !.marks=Append(@,Mark(x))]
 [] k=6 -> [x EXCEPT !.answer=Answer("some",2)]
 [] k=7 -> [x EXCEPT !.answer=Answer("both",2), !.metadata=1]
 [] k=8 -> [x EXCEPT !.marks=Append(@,Mark(x))]
 [] k=9 -> [x EXCEPT !.attached=FALSE, !.answer=Blank, !.saved=x.answer]
 [] k=10 -> [x EXCEPT !.attached=TRUE, !.answer=x.saved, !.saved=Blank]
 [] k=11 -> [x EXCEPT !.attached=FALSE, !.answer=Blank, !.saved=x.answer]
 [] k=12 -> [x EXCEPT !.lens="none", !.saved=Blank]
 [] k=13 -> Empty
 [] OTHER -> x
VARIABLES stages, records, refusedOK, peerOK, disclosed
vars == <<stages,records,refusedOK,peerOK,disclosed>>
Init == /\ stages=[t \in Teams |-> 0] /\ records=[t \in Teams |-> Empty]
        /\ refusedOK=TRUE /\ peerOK=TRUE /\ disclosed=FALSE
Apply(t,local,committed) ==
 LET k == stages[t]
     allowed == local /\ committed /\ k<14
     next == IF allowed THEN [records EXCEPT ![t]=Progress(k,@)] ELSE records
 IN /\ records'=next /\ stages'=IF allowed THEN [stages EXCEPT ![t]=@+1] ELSE stages
    /\ refusedOK'=IF ~local \/ ~committed THEN next=records ELSE TRUE
    /\ peerOK'=\A other \in Teams\{t}: next[other]=records[other]
    /\ UNCHANGED disclosed
DraftAttach(t) ==
 LET x == records[t]
 IN /\ stages[t]=2 /\ records'=[records EXCEPT ![t].attached=(x.lens="v1")]
    /\ UNCHANGED <<stages,refusedOK,peerOK,disclosed>>
Observe(t,local) ==
 /\ disclosed'=(~local /\ Len(IF local THEN records[t].marks ELSE <<>>)>0)
 /\ UNCHANGED <<stages,records,refusedOK,peerOK>>
Next == \/ \E t \in Teams, local \in BOOLEAN, committed \in BOOLEAN: Apply(t,local,committed)
        \/ \E t \in Teams: DraftAttach(t)
        \/ \E t \in Teams, local \in BOOLEAN: Observe(t,local)
TypeOK == /\ stages \in [Teams -> 0..14] /\ refusedOK \in BOOLEAN /\ peerOK \in BOOLEAN /\ disclosed \in BOOLEAN
DeniedAtomic == refusedOK
PeerFrame == peerOK
NoForeignRead == ~disclosed
PublishedBeforeAttach == \A t \in Teams: records[t].attached => records[t].work /\ records[t].lens="v1"
LiveSelection == \A t \in Teams:
  /\ (stages[t] \in 5..6 => records[t].answer.risk="HIGH")
  /\ (stages[t]=7 => records[t].answer.risk="MEDIUM")
  /\ (stages[t] \in 8..9 => records[t].answer.risk="NONE")
FirstSnapshot == \A t \in Teams: stages[t] \in 6..13 => Len(records[t].marks)>=1 /\ records[t].marks[1]=First
DistinctMilestones == \A t \in Teams: stages[t] \in 9..13 => records[t].marks= <<First,Second>>
CleanReassociation == \A t \in Teams:
  stages[t] \in {10,12,13} => records[t].answer=Blank
RestoreReassociation == \A t \in Teams:
  /\ (stages[t] \in {10,12} => records[t].answer=Blank /\ records[t].saved=Second.answer)
  /\ (stages[t]=11 => records[t].answer=Second.answer /\ records[t].saved=Blank)
  /\ (stages[t]=13 => records[t].answer=Blank /\ records[t].saved=Blank)
Cleanup == \A t \in Teams: stages[t]=14 => records[t]=Empty
PositiveOperations == \A t \in Teams:
  /\ (stages[t] \in 1..2 => records[t].lens="draft")
  /\ (stages[t] \in 2..13 => records[t].work)
  /\ (stages[t] \in 3..12 => records[t].lens="v1")
  /\ (stages[t] \in 4..9 \/ stages[t]=11 => records[t].attached)
  /\ (stages[t] \in {10,12,13} => ~records[t].attached)
  /\ (stages[t]=13 => records[t].lens="none")
====
