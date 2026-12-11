-------------------------- MODULE DataSyncExecutions --------------------------
\* One DataSync task and its executions. An execution starts LAUNCHING, or
\* QUEUED behind the task's active execution; it runs once the engine clock is
\* at least its launch time plus the launch delay, and the whole transfer
\* either commits (SUCCESS) or leaves the destination as it was (ERROR).
\* Cancelling a LAUNCHING or QUEUED execution ends it in ERROR with nothing
\* written. A finished or cancelled LAUNCHING execution launches the oldest
\* queued one.
EXTENDS Naturals, FiniteSets
Execs == 1..4
MaxQueue == 2
Delay == 1
MaxClock == 3
Statuses == {"none","QUEUED","LAUNCHING","SUCCESS","ERROR"}
VARIABLES now, st, launch, ran, ranAt, written, disabled
vars == <<now,st,launch,ran,ranAt,written,disabled>>

Active == {e \in Execs : st[e] \in {"QUEUED","LAUNCHING"}}
Queued == {e \in Execs : st[e]="QUEUED"}
Earliest(S) == CHOOSE e \in S : \A f \in S : e <= f

Init == /\ now=0 /\ st=[e \in Execs |-> "none"] /\ launch=[e \in Execs |-> 0]
        /\ ran=[e \in Execs |-> FALSE] /\ ranAt=[e \in Execs |-> 0]
        /\ written={} /\ disabled=[e \in Execs |-> FALSE]

Tick == /\ now<MaxClock /\ now'=now+1
        /\ UNCHANGED <<st,launch,ran,ranAt,written,disabled>>

\* StartTaskExecution, in start order. With an active execution it queues
\* unless TaskQueueing is DISABLED or the queue is full; a refusal is no step.
Start(e,off) ==
  /\ st[e]="none" /\ \A f \in Execs : f<e => st[f] # "none"
  /\ disabled'=[disabled EXCEPT ![e]=off]
  /\ IF Active = {}
     THEN st'=[st EXCEPT ![e]="LAUNCHING"] /\ launch'=[launch EXCEPT ![e]=now]
     ELSE /\ ~off /\ Cardinality(Queued) < MaxQueue
          /\ st'=[st EXCEPT ![e]="QUEUED"] /\ UNCHANGED launch
  /\ UNCHANGED <<now,ran,ranAt,written>>

\* Ends execution e with a status and launches the oldest queued one at t.
Finish(e,result,t) ==
  LET s1 == [st EXCEPT ![e]=result]
      Q == {f \in Execs : s1[f]="QUEUED"}
  IN /\ st'=IF Q={} THEN s1 ELSE [s1 EXCEPT ![Earliest(Q)]="LAUNCHING"]
     /\ launch'=IF Q={} THEN launch ELSE [launch EXCEPT ![Earliest(Q)]=t]

\* The first DataSync request at or after the launch delay runs the transfer.
Run(e,ok) ==
  /\ st[e]="LAUNCHING" /\ now >= launch[e]+Delay
  /\ Finish(e, IF ok THEN "SUCCESS" ELSE "ERROR", launch[e]+Delay)
  /\ ran'=[ran EXCEPT ![e]=TRUE] /\ ranAt'=[ranAt EXCEPT ![e]=now]
  /\ written'=IF ok THEN written \cup {e} ELSE written
  /\ UNCHANGED <<now,disabled>>

Cancel(e) ==
  /\ st[e] \in {"QUEUED","LAUNCHING"}
  /\ IF st[e]="LAUNCHING" THEN Finish(e,"ERROR",now)
     ELSE st'=[st EXCEPT ![e]="ERROR"] /\ UNCHANGED launch
  /\ written'=written
  /\ UNCHANGED <<now,ran,ranAt,disabled>>

Next == Tick
        \/ (\E e \in Execs, off \in BOOLEAN : Start(e,off))
        \/ (\E e \in Execs, ok \in BOOLEAN : Run(e,ok))
        \/ (\E e \in Execs : Cancel(e))
        \/ UNCHANGED vars

TypeOK == /\ now \in 0..MaxClock /\ st \in [Execs -> Statuses] /\ launch \in [Execs -> 0..MaxClock]
          /\ ran \in [Execs -> BOOLEAN] /\ ranAt \in [Execs -> 0..MaxClock]
          /\ written \subseteq Execs /\ disabled \in [Execs -> BOOLEAN]
OneLaunching == Cardinality({e \in Execs : st[e]="LAUNCHING"}) <= 1
WritesOnlyFromSuccess == written \subseteq {e \in Execs : st[e]="SUCCESS"}
SuccessWrote == \A e \in Execs : st[e]="SUCCESS" => e \in written
RunsAfterDelay == \A e \in Execs : ran[e] => ranAt[e] >= launch[e]+Delay
QueueBounded == Cardinality(Queued) <= MaxQueue
FifoLaunch == \A e,f \in Execs : (st[e]="QUEUED" /\ st[f]="LAUNCHING") => f<e
QueueingDisabledNeverQueued == \A e \in Execs : st[e]="QUEUED" => ~disabled[e]
=============================================================================
