----------------------- MODULE SimpleWorkflowExecution -----------------------
EXTENDS Naturals
VARIABLES st, dec, pend, act, sched, fin, lost
vars == <<st,dec,pend,act,sched,fin,lost>>
Runs == {"r1","r2"}

\* Two runs share one workflowId. st is the execution status, dec the single
\* decision task, pend an event held while the decision task is open, act the
\* single activity task. sched and fin count activity tasks scheduled and
\* finished. lost remembers a close decision that discarded a held event.
Init == /\ st=[r \in Runs |-> "none"] /\ dec=[r \in Runs |-> "none"] /\ pend=[r \in Runs |-> FALSE]
        /\ act=[r \in Runs |-> "none"] /\ sched=[r \in Runs |-> 0] /\ fin=[r \in Runs |-> 0] /\ lost=[r \in Runs |-> FALSE]

Unhandled(r) == pend[r]
TerminatedActivity(r) == "none"

StartRun(r) == /\ st[r]="none" /\ \A s \in Runs : st[s]#"open"
               /\ st'=[st EXCEPT ![r]="open"] /\ dec'=[dec EXCEPT ![r]="scheduled"]
               /\ UNCHANGED <<pend,act,sched,fin,lost>>

PollDecision(r) == /\ st[r]="open" /\ dec[r]="scheduled" /\ dec'=[dec EXCEPT ![r]="started"]
                   /\ UNCHANGED <<st,pend,act,sched,fin,lost>>

Signal(r) == /\ st[r]="open"
             /\ pend'=[pend EXCEPT ![r]=(dec[r]="started")]
             /\ dec'=[dec EXCEPT ![r]=IF dec[r]="none" THEN "scheduled" ELSE dec[r]]
             /\ UNCHANGED <<st,act,sched,fin,lost>>

ScheduleActivity(r) == /\ st[r]="open" /\ dec[r]="started" /\ act[r]="none" /\ sched[r]<2
                       /\ act'=[act EXCEPT ![r]="scheduled"] /\ sched'=[sched EXCEPT ![r]=sched[r]+1]
                       /\ dec'=[dec EXCEPT ![r]=IF pend[r] THEN "scheduled" ELSE "none"]
                       /\ pend'=[pend EXCEPT ![r]=FALSE]
                       /\ UNCHANGED <<st,fin,lost>>

PollActivity(r) == /\ st[r]="open" /\ act[r]="scheduled" /\ act'=[act EXCEPT ![r]="started"]
                   /\ UNCHANGED <<st,dec,pend,sched,fin,lost>>

FinishActivity(r) == /\ st[r]="open" /\ act[r]="started" /\ fin[r]<2
                     /\ act'=[act EXCEPT ![r]="none"] /\ fin'=[fin EXCEPT ![r]=fin[r]+1]
                     /\ pend'=[pend EXCEPT ![r]=(dec[r]="started")]
                     /\ dec'=[dec EXCEPT ![r]=IF dec[r]="none" THEN "scheduled" ELSE dec[r]]
                     /\ UNCHANGED <<st,sched,lost>>

CloseDecision(r) == /\ st[r]="open" /\ dec[r]="started"
                    /\ IF Unhandled(r)
                       THEN /\ dec'=[dec EXCEPT ![r]="scheduled"] /\ pend'=[pend EXCEPT ![r]=FALSE]
                            /\ UNCHANGED <<st,act,sched,fin,lost>>
                       ELSE /\ st'=[st EXCEPT ![r]="closed"] /\ dec'=[dec EXCEPT ![r]="none"]
                            /\ pend'=[pend EXCEPT ![r]=FALSE] /\ act'=[act EXCEPT ![r]="none"]
                            /\ lost'=[lost EXCEPT ![r]=pend[r]]
                            /\ UNCHANGED <<sched,fin>>

Terminate(r) == /\ st[r]="open" /\ st'=[st EXCEPT ![r]="closed"] /\ dec'=[dec EXCEPT ![r]="none"]
                /\ pend'=[pend EXCEPT ![r]=FALSE] /\ act'=[act EXCEPT ![r]=TerminatedActivity(r)]
                /\ UNCHANGED <<sched,fin,lost>>

Next == \E r \in Runs : StartRun(r) \/ PollDecision(r) \/ Signal(r) \/ ScheduleActivity(r) \/ PollActivity(r)
                        \/ FinishActivity(r) \/ CloseDecision(r) \/ Terminate(r)
                        \/ UNCHANGED vars

TypeOK == /\ st \in [Runs -> {"none","open","closed"}] /\ dec \in [Runs -> {"none","scheduled","started"}]
          /\ pend \in [Runs -> BOOLEAN] /\ act \in [Runs -> {"none","scheduled","started"}]
          /\ sched \in [Runs -> 0..2] /\ fin \in [Runs -> 0..2] /\ lost \in [Runs -> BOOLEAN]
OneOpenPerWorkflowId == \A r,s \in Runs : (st[r]="open" /\ st[s]="open") => r=s
ClosedHasNoOpenTasks == \A r \in Runs : st[r]="closed" => (dec[r]="none" /\ act[r]="none" /\ ~pend[r])
HeldEventNeedsOpenDecision == \A r \in Runs : pend[r] => (st[r]="open" /\ dec[r]="started")
NoEventLostToClose == \A r \in Runs : ~lost[r]
ActivityTokenSingleUse == \A r \in Runs : fin[r] <= sched[r]
=============================================================================
