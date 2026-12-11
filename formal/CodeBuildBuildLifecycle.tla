----------------------- MODULE CodeBuildBuildLifecycle -----------------------
EXTENDS Naturals, FiniteSets
\* Two builds of one project whose concurrentBuildLimit is Limit, on a clock
\* that only reads move. The clock may step back once, as a wall clock can.
\* A build is its start, its natural end, the phase that fails (if any) and
\* an optional stop; its status is computed on read.
CONSTANTS Builds, MaxClock, Timeout, Limit
VARIABLES clock, back, st, start, dur, fail, stop, seen, num, next, gone
vars == <<clock,back,st,start,dur,fail,stop,seen,num,next,gone>>
Fails == {"none","build"}
Terminal == {"SUCCEEDED","FAILED","TIMED_OUT","STOPPED"}
None == MaxClock + 1

EndAt(b) == start[b] + (IF dur[b] > Timeout THEN Timeout ELSE dur[b])
Outcome(b) == IF dur[b] > Timeout THEN "TIMED_OUT" ELSE IF fail[b] # "none" THEN "FAILED" ELSE "SUCCEEDED"
\* A build is read at its start when the clock is behind it.
At(b) == IF clock < start[b] THEN start[b] ELSE clock
Status(b) == IF stop[b] # None THEN "STOPPED" ELSE IF At(b) < EndAt(b) THEN "IN_PROGRESS" ELSE Outcome(b)
Running == {b \in Builds : st[b]="live" /\ Status(b)="IN_PROGRESS"}

Init == /\ clock=0 /\ back=FALSE /\ st=[b \in Builds |-> "none"] /\ start=[b \in Builds |-> 0]
        /\ dur=[b \in Builds |-> 0] /\ fail=[b \in Builds |-> "none"] /\ stop=[b \in Builds |-> None]
        /\ seen=[b \in Builds |-> "none"] /\ num=[b \in Builds |-> 0] /\ next=1
        /\ gone=[b \in Builds |-> "no"]

Start(b,d,f) == /\ st[b]="none" /\ Cardinality(Running) < Limit
                /\ st'=[st EXCEPT ![b]="live"] /\ start'=[start EXCEPT ![b]=clock]
                /\ dur'=[dur EXCEPT ![b]=d] /\ fail'=[fail EXCEPT ![b]=f]
                /\ num'=[num EXCEPT ![b]=next] /\ next'=next+1
                /\ UNCHANGED <<clock,back,stop,seen,gone>>
Tick == /\ clock < MaxClock /\ clock'=clock+1 /\ UNCHANGED <<back,st,start,dur,fail,stop,seen,num,next,gone>>
\* The engine clock steps back by one, at most once.
TickBack == /\ ~back /\ clock > 0 /\ clock'=clock-1 /\ back'=TRUE
            /\ UNCHANGED <<st,start,dur,fail,stop,seen,num,next,gone>>
Stop(b) == /\ st[b]="live"
           /\ stop'=IF Status(b)="IN_PROGRESS" THEN [stop EXCEPT ![b]=At(b)] ELSE stop
           /\ UNCHANGED <<clock,back,st,start,dur,fail,seen,num,next,gone>>
Read(b) == /\ st[b]="live" /\ seen'=[seen EXCEPT ![b]=Status(b)]
           /\ UNCHANGED <<clock,back,st,start,dur,fail,stop,num,next,gone>>
Delete(b) == /\ st[b]="live" /\ Status(b) # "IN_PROGRESS"
             /\ st'=[st EXCEPT ![b]="deleted"] /\ gone'=[gone EXCEPT ![b]=Status(b)]
             /\ UNCHANGED <<clock,back,start,dur,fail,stop,seen,num,next>>
Next == \/ Tick \/ TickBack
        \/ \E b \in Builds : Stop(b) \/ Read(b) \/ Delete(b)
        \/ \E b \in Builds, d \in 0..(Timeout+1), f \in Fails : Start(b,d,f)
        \/ UNCHANGED vars

TypeOK == /\ clock \in 0..MaxClock /\ back \in BOOLEAN /\ next \in 1..(Cardinality(Builds)+1)
          /\ \A b \in Builds : st[b] \in {"none","live","deleted"} /\ stop[b] \in 0..None
\* Running builds are counted at the clock, so a clock that stepped back can
\* run a finished build again; the limit is claimed only for a forward clock.
LimitHolds == ~back => Cardinality(Running) <= Limit
TimeoutEnds == \A b \in Builds : st[b]="live" /\ clock >= start[b]+Timeout => Status(b) # "IN_PROGRESS"
TimedOutOnlyWhenLonger == \A b \in Builds : st[b]="live" /\ Status(b)="TIMED_OUT" <=> st[b]="live" /\ stop[b]=None /\ clock >= EndAt(b) /\ dur[b] > Timeout
\* A stop is a recorded fact and stays final whatever the clock does; an
\* outcome computed from the clock is final while the clock only moves on.
TerminalIsFinal == \A b \in Builds : st[b]="live" /\ seen[b] \in Terminal /\ (~back \/ seen[b]="STOPPED") => Status(b)=seen[b]
StopOnlyWhileRunning == \A b \in Builds : stop[b] # None => stop[b] < EndAt(b)
DeletedWasComplete == \A b \in Builds : st[b]="deleted" => gone[b] \in Terminal
NumbersNeverReused == \A a,b \in Builds : a # b /\ st[a] # "none" /\ st[b] # "none" => num[a] # num[b]
=============================================================================
