----------------------- MODULE CodeBuildBuildLifecycle -----------------------
EXTENDS Naturals, FiniteSets
\* Two builds of one project whose concurrentBuildLimit is Limit, on a clock
\* that only reads move. A build is its start, its natural end, the phase
\* that fails (if any) and an optional stop; its status is computed on read.
CONSTANTS Builds, MaxClock, Timeout, Limit
VARIABLES clock, st, start, dur, fail, stop, seen, num, next, gone
vars == <<clock,st,start,dur,fail,stop,seen,num,next,gone>>
Fails == {"none","install","pre_build","build"}
Terminal == {"SUCCEEDED","FAILED","TIMED_OUT","STOPPED"}
None == MaxClock + 1

EndAt(b) == start[b] + (IF dur[b] > Timeout THEN Timeout ELSE dur[b])
Outcome(b) == IF dur[b] > Timeout THEN "TIMED_OUT" ELSE IF fail[b] # "none" THEN "FAILED" ELSE "SUCCEEDED"
Status(b) == IF stop[b] # None THEN "STOPPED" ELSE IF clock < EndAt(b) THEN "IN_PROGRESS" ELSE Outcome(b)
Running == {b \in Builds : st[b]="live" /\ Status(b)="IN_PROGRESS"}
\* The buildspec phases that run, by the first phase that fails.
Ran(f) == IF f="install" THEN {"INSTALL"} ELSE IF f="pre_build" THEN {"INSTALL","PRE_BUILD"}
          ELSE {"INSTALL","PRE_BUILD","BUILD","POST_BUILD"}

Init == /\ clock=0 /\ st=[b \in Builds |-> "none"] /\ start=[b \in Builds |-> 0]
        /\ dur=[b \in Builds |-> 0] /\ fail=[b \in Builds |-> "none"] /\ stop=[b \in Builds |-> None]
        /\ seen=[b \in Builds |-> "none"] /\ num=[b \in Builds |-> 0] /\ next=1
        /\ gone=[b \in Builds |-> "no"]

Start(b,d,f) == /\ st[b]="none" /\ Cardinality(Running) < Limit
                /\ st'=[st EXCEPT ![b]="live"] /\ start'=[start EXCEPT ![b]=clock]
                /\ dur'=[dur EXCEPT ![b]=d] /\ fail'=[fail EXCEPT ![b]=f]
                /\ num'=[num EXCEPT ![b]=next] /\ next'=next+1
                /\ UNCHANGED <<clock,stop,seen,gone>>
Tick == /\ clock < MaxClock /\ clock'=clock+1 /\ UNCHANGED <<st,start,dur,fail,stop,seen,num,next,gone>>
Stop(b) == /\ st[b]="live"
           /\ stop'=IF Status(b)="IN_PROGRESS" THEN [stop EXCEPT ![b]=clock] ELSE stop
           /\ UNCHANGED <<clock,st,start,dur,fail,seen,num,next,gone>>
Read(b) == /\ st[b]="live" /\ seen'=[seen EXCEPT ![b]=Status(b)]
           /\ UNCHANGED <<clock,st,start,dur,fail,stop,num,next,gone>>
Delete(b) == /\ st[b]="live" /\ Status(b) # "IN_PROGRESS"
             /\ st'=[st EXCEPT ![b]="deleted"] /\ gone'=[gone EXCEPT ![b]=Status(b)]
             /\ UNCHANGED <<clock,start,dur,fail,stop,seen,num,next>>
Next == \/ Tick
        \/ \E b \in Builds : Stop(b) \/ Read(b) \/ Delete(b)
        \/ \E b \in Builds, d \in 1..(Timeout+1), f \in Fails : Start(b,d,f)
        \/ UNCHANGED vars

TypeOK == /\ clock \in 0..MaxClock /\ next \in 1..(Cardinality(Builds)+1)
          /\ \A b \in Builds : st[b] \in {"none","live","deleted"} /\ stop[b] \in 0..None
LimitHolds == Cardinality(Running) <= Limit
TimeoutEnds == \A b \in Builds : st[b]="live" /\ clock >= start[b]+Timeout => Status(b) # "IN_PROGRESS"
TimedOutOnlyWhenLonger == \A b \in Builds : st[b]="live" /\ Status(b)="TIMED_OUT" <=> st[b]="live" /\ stop[b]=None /\ clock >= EndAt(b) /\ dur[b] > Timeout
TerminalIsFinal == \A b \in Builds : st[b]="live" /\ seen[b] \in Terminal => Status(b)=seen[b]
StopOnlyWhileRunning == \A b \in Builds : stop[b] # None => stop[b] < EndAt(b)
DeletedWasComplete == \A b \in Builds : st[b]="deleted" => gone[b] \in Terminal
NumbersNeverReused == \A a,b \in Builds : a # b /\ st[a] # "none" /\ st[b] # "none" => num[a] # num[b]
PostBuildAfterFailedBuild == \A b \in Builds : st[b] # "none" =>
    /\ ("POST_BUILD" \in Ran(fail[b]) <=> fail[b] \notin {"install","pre_build"})
    /\ ("BUILD" \in Ran(fail[b]) <=> "POST_BUILD" \in Ran(fail[b]))
    /\ (fail[b]="install" => "PRE_BUILD" \notin Ran(fail[b]))
=============================================================================
