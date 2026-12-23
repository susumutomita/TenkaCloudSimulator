----------------------- MODULE SimpleWorkflowExecution -----------------------
EXTENDS Naturals
VARIABLES st, dec, pend, act, sched, fin, lost, timer, kid, told
vars == <<st,dec,pend,act,sched,fin,lost,timer,kid,told>>
Runs == {"r1","r2"}

\* Two runs share one workflowId. st is the execution status, dec the single
\* decision task, pend an event held while the decision task is open, act the
\* single activity task. sched and fin count activity tasks scheduled and
\* finished. lost remembers a close decision that discarded a held event.
\* timer is one timer. kid is one child execution of the run and told counts
\* how often its close was reported to the open parent. A run that continues as
\* new closes and opens the other run in one step. The child policy is TERMINATE.
Init == /\ st=[r \in Runs |-> "none"] /\ dec=[r \in Runs |-> "none"] /\ pend=[r \in Runs |-> FALSE]
        /\ act=[r \in Runs |-> "none"] /\ sched=[r \in Runs |-> 0] /\ fin=[r \in Runs |-> 0] /\ lost=[r \in Runs |-> FALSE]
        /\ timer=[r \in Runs |-> FALSE] /\ kid=[r \in Runs |-> "none"] /\ told=[r \in Runs |-> 0]

Unhandled(r) == pend[r]
TerminatedActivity(r) == "none"
ClosedTimer(r) == FALSE
PolicyApplied(r) == IF kid[r]="open" THEN "terminated" ELSE kid[r]
ContinuedStatus(r) == "closed"
links == <<timer,kid,told>>
Wake(r) == /\ pend'=[pend EXCEPT ![r]=(dec[r]="started")]
           /\ dec'=[dec EXCEPT ![r]=IF dec[r]="none" THEN "scheduled" ELSE dec[r]]
Decided(r) == /\ dec'=[dec EXCEPT ![r]=IF pend[r] THEN "scheduled" ELSE "none"]
              /\ pend'=[pend EXCEPT ![r]=FALSE]

StartRun(r) == /\ st[r]="none" /\ \A s \in Runs : st[s]#"open"
               /\ st'=[st EXCEPT ![r]="open"] /\ dec'=[dec EXCEPT ![r]="scheduled"]
               /\ UNCHANGED <<pend,act,sched,fin,lost,links>>

PollDecision(r) == /\ st[r]="open" /\ dec[r]="scheduled" /\ dec'=[dec EXCEPT ![r]="started"]
                   /\ UNCHANGED <<st,pend,act,sched,fin,lost,links>>

Signal(r) == /\ st[r]="open"
             /\ Wake(r) /\ UNCHANGED <<st,act,sched,fin,lost,links>>

ScheduleActivity(r) == /\ st[r]="open" /\ dec[r]="started" /\ act[r]="none" /\ sched[r]<2
                       /\ act'=[act EXCEPT ![r]="scheduled"] /\ sched'=[sched EXCEPT ![r]=sched[r]+1]
                       /\ Decided(r) /\ UNCHANGED <<st,fin,lost,links>>

PollActivity(r) == /\ st[r]="open" /\ act[r]="scheduled" /\ act'=[act EXCEPT ![r]="started"]
                   /\ UNCHANGED <<st,dec,pend,sched,fin,lost,links>>

FinishActivity(r) == /\ st[r]="open" /\ act[r]="started" /\ fin[r]<2
                     /\ act'=[act EXCEPT ![r]="none"] /\ fin'=[fin EXCEPT ![r]=fin[r]+1]
                     /\ Wake(r) /\ UNCHANGED <<st,sched,lost,links>>

CloseDecision(r) == /\ st[r]="open" /\ dec[r]="started"
                    /\ IF Unhandled(r)
                       THEN /\ dec'=[dec EXCEPT ![r]="scheduled"] /\ pend'=[pend EXCEPT ![r]=FALSE]
                            /\ UNCHANGED <<st,act,sched,fin,lost,links>>
                       ELSE /\ st'=[st EXCEPT ![r]="closed"] /\ dec'=[dec EXCEPT ![r]="none"]
                            /\ pend'=[pend EXCEPT ![r]=FALSE] /\ act'=[act EXCEPT ![r]="none"]
                            /\ lost'=[lost EXCEPT ![r]=pend[r]]
                            /\ timer'=[timer EXCEPT ![r]=ClosedTimer(r)] /\ UNCHANGED <<sched,fin,kid,told>>

Terminate(r) == /\ st[r]="open" /\ st'=[st EXCEPT ![r]="terminated"] /\ dec'=[dec EXCEPT ![r]="none"]
                /\ pend'=[pend EXCEPT ![r]=FALSE] /\ act'=[act EXCEPT ![r]=TerminatedActivity(r)]
                /\ timer'=[timer EXCEPT ![r]=ClosedTimer(r)] /\ kid'=[kid EXCEPT ![r]=PolicyApplied(r)]
                /\ UNCHANGED <<sched,fin,lost,told>>

StartTimer(r) == /\ st[r]="open" /\ dec[r]="started" /\ ~timer[r] /\ timer'=[timer EXCEPT ![r]=TRUE]
                 /\ Decided(r) /\ UNCHANGED <<st,act,sched,fin,lost,kid,told>>

FireTimer(r) == /\ st[r]="open" /\ timer[r] /\ timer'=[timer EXCEPT ![r]=FALSE]
                /\ Wake(r) /\ UNCHANGED <<st,act,sched,fin,lost,kid,told>>

\* The started child is reported to the parent, so a decision task follows.
StartChild(r) == /\ st[r]="open" /\ dec[r]="started" /\ kid[r]="none" /\ kid'=[kid EXCEPT ![r]="open"]
                 /\ dec'=[dec EXCEPT ![r]="scheduled"] /\ pend'=[pend EXCEPT ![r]=FALSE]
                 /\ UNCHANGED <<st,act,sched,fin,lost,timer,told>>

CloseChild(r) == /\ kid[r]="open" /\ kid'=[kid EXCEPT ![r]="closed"]
                 /\ IF st[r]="open" THEN Wake(r) /\ told'=[told EXCEPT ![r]=told[r]+1] ELSE UNCHANGED <<dec,pend,told>>
                 /\ UNCHANGED <<st,act,sched,fin,lost,timer>>

ContinueAsNew(r,s) == /\ st[r]="open" /\ dec[r]="started" /\ ~Unhandled(r) /\ st[s]="none"
                      /\ st'=[st EXCEPT ![r]=ContinuedStatus(r), ![s]="open"] /\ dec'=[dec EXCEPT ![r]="none", ![s]="scheduled"]
                      /\ pend'=[pend EXCEPT ![r]=FALSE] /\ act'=[act EXCEPT ![r]="none"]
                      /\ timer'=[timer EXCEPT ![r]=ClosedTimer(r)] /\ lost'=[lost EXCEPT ![r]=pend[r]]
                      /\ UNCHANGED <<sched,fin,kid,told>>

Next == \E r \in Runs : StartRun(r) \/ PollDecision(r) \/ Signal(r) \/ ScheduleActivity(r) \/ PollActivity(r)
                        \/ FinishActivity(r) \/ CloseDecision(r) \/ Terminate(r)
                        \/ StartTimer(r) \/ FireTimer(r) \/ StartChild(r) \/ CloseChild(r)
                        \/ (\E s \in Runs : ContinueAsNew(r,s))
                        \/ UNCHANGED vars

TypeOK == /\ st \in [Runs -> {"none","open","closed","terminated"}] /\ dec \in [Runs -> {"none","scheduled","started"}]
          /\ pend \in [Runs -> BOOLEAN] /\ act \in [Runs -> {"none","scheduled","started"}]
          /\ sched \in [Runs -> 0..2] /\ fin \in [Runs -> 0..2] /\ lost \in [Runs -> BOOLEAN]
          /\ timer \in [Runs -> BOOLEAN] /\ kid \in [Runs -> {"none","open","closed","terminated"}] /\ told \in [Runs -> 0..1]
OneOpenPerWorkflowId == \A r,s \in Runs : (st[r]="open" /\ st[s]="open") => r=s
ClosedHasNoOpenTasks == \A r \in Runs : st[r] \in {"closed","terminated"} => (dec[r]="none" /\ act[r]="none" /\ ~pend[r] /\ ~timer[r])
HeldEventNeedsOpenDecision == \A r \in Runs : pend[r] => (st[r]="open" /\ dec[r]="started")
NoEventLostToClose == \A r \in Runs : ~lost[r]
TerminatedLeavesNoChild == \A r \in Runs : st[r]="terminated" => kid[r]#"open"
OpenParentKnowsItsChild == \A r \in Runs : (st[r]="open" /\ kid[r]="closed") => told[r]=1
ActivityTokenSingleUse == \A r \in Runs : fin[r] <= sched[r]
=============================================================================
