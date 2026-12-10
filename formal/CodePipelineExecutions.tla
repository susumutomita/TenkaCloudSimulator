----------------------- MODULE CodePipelineExecutions -----------------------
EXTENDS Naturals, FiniteSets
\* Three executions of one pipeline with a source stage, a manual approval
\* stage and a deploy stage. The source and the deploy complete inside the
\* request; the approval holds its stage until it is answered or times out.
VARIABLES mode, st, ending, answer, stopped, cancelled, deployed, entered, enteredAt, deadline, final, clock, version, next
vars == <<mode,st,ending,answer,stopped,cancelled,deployed,entered,enteredAt,deadline,final,clock,version,next>>
E == 1..3
D == 2
Horizon == 4
Terminal == {"Succeeded","Failed","Stopped","Superseded","Cancelled"}
Status == {"none","waiting","gate"} \cup Terminal

Max(S) == CHOOSE x \in S : \A y \in S : y <= x
Min(S) == CHOOSE x \in S : \A y \in S : x <= y
Waiting(s) == {e \in E : s[e]="waiting"}
Locked(s) == \E e \in E : s[e]="gate"
Active(s) == {e \in E : s[e] \in {"waiting","gate"}}
\* A more recent execution replaces the ones waiting in front of the stage.
Super(s) == IF mode="SUPERSEDED" /\ Waiting(s) # {}
            THEN [e \in E |-> IF s[e]="waiting" /\ e # Max(Waiting(s)) THEN "Superseded" ELSE s[e]] ELSE s
\* A free stage takes one waiting execution: the oldest of a queue.
Enters(s) == IF ~Locked(Super(s)) /\ Waiting(Super(s)) # {} THEN {Min(Waiting(Super(s)))} ELSE {}
Rest(s) == [e \in E |-> IF e \in Enters(s) THEN "gate" ELSE Super(s)[e]]
Commit(s,now) == /\ st'=Rest(s)
                 /\ entered'=entered \cup Enters(s)
                 /\ enteredAt'=[e \in E |-> IF e \in Enters(s) THEN now ELSE enteredAt[e]]
                 /\ deadline'=[e \in E |-> IF e \in Enters(s) THEN now+D ELSE deadline[e]]
                 /\ final'=[e \in E |-> IF final[e]="none" /\ Rest(s)[e] \in Terminal THEN Rest(s)[e] ELSE final[e]]
\* What an execution becomes when its open approval completes.
EndOf(e,normal) == IF ending[e]="stop" THEN "Stopped" ELSE IF ending[e]="cancel" THEN "Cancelled" ELSE normal

Init == /\ mode \in {"SUPERSEDED","QUEUED"} /\ st=[e \in E |-> "none"] /\ ending=[e \in E |-> "none"]
        /\ answer=[e \in E |-> "none"] /\ stopped={} /\ cancelled={} /\ deployed={} /\ entered={}
        /\ enteredAt=[e \in E |-> 0] /\ deadline=[e \in E |-> 0] /\ final=[e \in E |-> "none"]
        /\ clock=0 /\ version=1 /\ next=1

\* The source action runs at once; a failed source fails the execution.
Start(sourceOK) == /\ next \in E
                   /\ Commit([st EXCEPT ![next]=IF sourceOK THEN "waiting" ELSE "Failed"],clock)
                   /\ next'=next+1
                   /\ UNCHANGED <<mode,ending,answer,stopped,cancelled,deployed,clock,version>>

Answer(e,approve) ==
  LET result == EndOf(e,IF approve THEN "Succeeded" ELSE "Failed")
  IN /\ st[e]="gate" /\ clock < deadline[e]
     /\ answer'=[answer EXCEPT ![e]=IF approve THEN "Approved" ELSE "Rejected"]
     /\ deployed'=IF result="Succeeded" THEN deployed \cup {e} ELSE deployed
     /\ Commit([st EXCEPT ![e]=result],clock)
     /\ UNCHANGED <<mode,ending,stopped,cancelled,clock,version,next>>

\* An inbound execution stops at once; one inside the stage waits for its
\* approval unless the caller abandons it.
Stop(e,abandon) ==
  /\ st[e] \in {"waiting","gate"} /\ (ending[e]="stop" => abandon)
  /\ stopped'=stopped \cup {e}
  /\ ending'=[ending EXCEPT ![e]="stop"]
  /\ Commit([st EXCEPT ![e]=IF st[e]="waiting" \/ abandon THEN "Stopped" ELSE st[e]],clock)
  /\ UNCHANGED <<mode,answer,cancelled,deployed,clock,version,next>>

\* A new declaration cancels waiting executions now and the one inside the
\* stage when its approval completes.
Update == /\ version=1 /\ version'=2
          /\ cancelled'=cancelled \cup Active(st)
          /\ ending'=[e \in E |-> IF st[e]="gate" /\ ending[e]="none" THEN "cancel" ELSE ending[e]]
          /\ Commit([e \in E |-> IF st[e]="waiting" THEN "Cancelled" ELSE st[e]],clock)
          /\ UNCHANGED <<mode,answer,stopped,deployed,clock,next>>

Tick == /\ clock < Horizon /\ clock'=clock+1
        /\ answer'=[e \in E |-> IF st[e]="gate" /\ deadline[e] <= clock+1 THEN "Expired" ELSE answer[e]]
        /\ Commit([e \in E |-> IF st[e]="gate" /\ deadline[e] <= clock+1 THEN EndOf(e,"Failed") ELSE st[e]],clock+1)
        /\ UNCHANGED <<mode,ending,stopped,cancelled,deployed,version,next>>

Next == \/ \E ok \in BOOLEAN : Start(ok)
        \/ \E e \in E, a \in BOOLEAN : Answer(e,a)
        \/ \E e \in E, a \in BOOLEAN : Stop(e,a)
        \/ Update \/ Tick
        \/ (clock=Horizon /\ UNCHANGED vars)

TypeOK == /\ st \in [E -> Status] /\ ending \in [E -> {"none","stop","cancel"}]
          /\ answer \in [E -> {"none","Approved","Rejected","Expired"}] /\ deployed \subseteq E
          /\ clock \in 0..Horizon /\ version \in 1..2 /\ next \in 1..4
StageLock == Cardinality({e \in E : st[e]="gate"}) <= 1
OneInbound == mode="SUPERSEDED" => Cardinality(Waiting(st)) <= 1
QueueOrder == mode="QUEUED" => \A e \in Waiting(st), f \in entered : f < e
NoIdleStage == Locked(st) \/ Waiting(st)={}
DeployNeedsApproval == \A e \in deployed : answer[e]="Approved" /\ e \notin stopped /\ e \notin cancelled
FullPeriod == \A e \in E : st[e]="gate" => deadline[e]=enteredAt[e]+D /\ clock < deadline[e]
TerminalFrame == \A e \in E : final[e] # "none" => st[e]=final[e]
=============================================================================
