----------------------- MODULE ApplicationScalingWorker -----------------------
EXTENDS Naturals
\* One team registers a provisioned table's read dimension. Its write dimension
\* and a separate team's table are independently observable. Window kinds are
\* summaries of real CloudWatch samples, not generated usage or wall time.
VARIABLES st, phase, input, now, selected, audit
vars == <<st,phase,input,now,selected,audit>>
Idle == "none"
Windows == {"schedule","twoHigh","oneHigh","fifteenLow","fourteenLow","gap",
            "otherSeries","openMinute","coolOut","coolIn","disableIn","equal"}
Cases == Windows \cup {"planFirst","noGrant","noTableGrant","appFirst"}
InitialStore == [table |-> 1, target |-> 0, bound |-> 0, plan |-> FALSE,
                 cap |-> 2, otherDim |-> 2, peer |-> 2, lower |-> 1, upper |-> 3,
                 scheduled |-> FALSE, executed |-> FALSE, failed |-> FALSE, policy |-> FALSE,
                 evaluated |-> FALSE, moves |-> 0]
Mark(kind) == audit' = [kind |-> kind, before |-> st, at |-> now, key |-> selected]
Init == /\ st = InitialStore /\ phase = "new" /\ input = Idle
        /\ now = 0 /\ selected = 0
        /\ audit = [kind |-> Idle, before |-> InitialStore, at |-> 0, key |-> 0]

Choose(i) == /\ phase = "new" /\ i \in Cases
             /\ input' = i /\ phase' = "register"
             /\ st' = [st EXCEPT !.plan = (i = "planFirst")]
             /\ Mark("choose") /\ UNCHANGED <<now,selected>>
Register == /\ phase = "register"
            /\ LET allowed == input # "noGrant" /\ input # "noTableGrant" /\ ~st.plan
               IN /\ st' = IF allowed THEN [st EXCEPT !.target = 1, !.bound = st.table] ELSE st
                  /\ phase' = IF allowed THEN "setup" ELSE "end"
            /\ Mark("register") /\ UNCHANGED <<input,now,selected>>
PlanClaim == /\ phase = "setup" /\ input = "appFirst"
             /\ st' = [st EXCEPT !.plan = (st.target = 0)]
             /\ phase' = "end" /\ Mark("plan") /\ UNCHANGED <<input,now,selected>>
Configure == /\ phase = "setup" /\ input \in Windows
             /\ st' = [st EXCEPT !.scheduled = (input = "schedule"), !.policy = (input # "schedule")]
             /\ phase' = "idle" /\ Mark("configure") /\ UNCHANGED <<input,now,selected>>
Clock == /\ phase \in {"idle","selected"} /\ now = 0 /\ now' = 1
         /\ st' = st /\ Mark("clock") /\ UNCHANGED <<phase,input,selected>>

\* The two UTC instants bracket a one-shot action and the next evaluation of
\* a completed metric minute. The worker reads durable pending work on start.
ScheduleReady == st.scheduled /\ now = 1 /\ ~st.executed
PolicyReady == st.policy /\ now = 1 /\ ~st.evaluated
SelectWork == /\ phase = "idle" /\ (ScheduleReady \/ PolicyReady)
              /\ selected' = st.target /\ phase' = "selected" /\ Mark("select")
              /\ UNCHANGED <<st,input,now>>
Describe == /\ phase = "idle" /\ st' = st /\ Mark("read")
            /\ UNCHANGED <<phase,input,now,selected>>
Restart == /\ phase \in {"idle","selected"} /\ phase' = "idle" /\ selected' = 0
           /\ st' = st /\ Mark("restart") /\ UNCHANGED <<input,now>>
RecreateTable == /\ phase = "selected" /\ st.table = 1
                 /\ st' = [st EXCEPT !.table = 2, !.cap = 2]
                 /\ Mark("replaceTable") /\ UNCHANGED <<phase,input,now,selected>>
\* Deregister, register a new target and attach its own tracking policy before
\* the selected worker runs. Its earlier samples predate the new policy.
ReplaceTarget == /\ phase = "selected" /\ st.target = 1 /\ st.table = st.bound
                 /\ st' = [st EXCEPT !.target = 2, !.bound = st.table,
                             !.scheduled = FALSE, !.policy = TRUE,
                             !.executed = FALSE, !.failed = FALSE, !.evaluated = FALSE]
                 /\ Mark("replaceTarget") /\ UNCHANGED <<phase,input,now,selected>>

\* Distinct representatives of closed contiguous buckets, incomplete inputs,
\* wrong series, cooldown and scale-in suppression. Three unit capacities bound
\* the high and low requested targets. No real minute elapses inside TLC.
High == input \in {"twoHigh","oneHigh","coolOut","otherSeries","openMinute","gap"}
SeriesMatches == input # "otherSeries"
ClosedWindow == input # "openMinute"
Contiguous == input # "gap"
Count == CASE input = "oneHigh" -> 1 [] input = "fourteenLow" -> 14
           [] High -> 2 [] OTHER -> 15
Want == IF st.target = 2 \/ ~SeriesMatches \/ ~ClosedWindow \/ ~Contiguous THEN st.cap
        ELSE IF High /\ Count >= 2 /\ input # "coolOut" THEN 3
        ELSE IF ~High /\ Count >= 15 /\ input \notin {"coolIn","disableIn","equal"} THEN 1
        ELSE st.cap
SetCapacity(old,goal) ==
    [old EXCEPT !.cap = goal, !.moves = IF goal # old.cap THEN old.moves + 1 ELSE old.moves]
Scheduled == [SetCapacity(st, 3) EXCEPT !.lower = 3, !.executed = TRUE]
Tracked == [SetCapacity(st, Want) EXCEPT !.evaluated = TRUE]
Finish(outcome) ==
    /\ phase = "selected" /\ outcome \in {"commit","cancel","fault"}
    /\ LET valid == selected = st.target /\ st.table = st.bound
           apply == valid /\ outcome = "commit"
           expiredAction == selected = st.target /\ st.table # st.bound /\ ScheduleReady /\ outcome = "commit"
       IN /\ st' = IF apply /\ ScheduleReady THEN Scheduled
                    ELSE IF apply /\ PolicyReady THEN Tracked
                    ELSE IF expiredAction THEN [st EXCEPT !.executed = TRUE, !.failed = TRUE] ELSE st
          /\ Mark(IF valid THEN outcome ELSE IF expiredAction THEN "failedAction" ELSE "stale")
    /\ phase' = "idle" /\ selected' = 0 /\ UNCHANGED <<input,now>>
Unregister == /\ phase = "idle" /\ st.target # 0
              /\ st' = [st EXCEPT !.target = 0, !.bound = 0, !.scheduled = FALSE,
                          !.policy = FALSE, !.evaluated = FALSE, !.executed = FALSE, !.failed = FALSE]
              /\ phase' = "end" /\ Mark("remove") /\ UNCHANGED <<input,now,selected>>
Next == (\E i \in Cases : Choose(i)) \/ Register \/ PlanClaim \/ Configure \/ Clock
        \/ SelectWork \/ Describe \/ Restart \/ RecreateTable \/ ReplaceTarget
        \/ (\E result \in {"commit","cancel","fault"} : Finish(result)) \/ Unregister
        \/ UNCHANGED vars

TypeOK == /\ st.table \in 1..2 /\ st.target \in 0..2 /\ st.bound \in 0..2 /\ now \in 0..1
          /\ st.cap \in 1..3 /\ st.moves \in 0..2 /\ st.lower \in 1..3 /\ st.upper = 3
          /\ phase \in {"new","register","setup","idle","selected","end"} /\ selected \in 0..2
          /\ st.plan \in BOOLEAN /\ st.scheduled \in BOOLEAN /\ st.executed \in BOOLEAN
          /\ st.failed \in BOOLEAN /\ st.policy \in BOOLEAN /\ st.evaluated \in BOOLEAN /\ input \in Cases \cup {Idle}
Authority == audit.kind = "register" /\ input \in {"noGrant","noTableGrant"} => st = audit.before
ExclusiveOwner == ~(st.plan /\ st.target # 0)
ClockDoesNotExecute == audit.kind = "clock" => st = audit.before
ReadKeepsWork == audit.kind = "read" => st = audit.before
RestartKeepsWork == audit.kind = "restart" => st = audit.before /\ selected = 0
RefusalPreservesStore == audit.kind \in {"cancel","fault","stale"} => st = audit.before
ExpiredScheduleRecorded == audit.kind = "failedAction" =>
                          st = [audit.before EXCEPT !.executed = TRUE, !.failed = TRUE]
ExactWorkerTarget == audit.kind \in {"commit","stale"} /\ st # audit.before =>
                     audit.key = audit.before.target /\ audit.before.table = audit.before.bound
OnlyWorkerAtDue == audit.kind = "commit" /\ st # audit.before => audit.at = 1
SelectedWorkIsDue == audit.kind = "select" => audit.at = 1
PendingOnly == audit.kind = "select" => (audit.before.scheduled /\ ~audit.before.executed)
                                         \/ (audit.before.policy /\ ~audit.before.evaluated)
ScheduledPublication == audit.kind = "commit" /\ audit.before.scheduled /\ audit.at = 1 =>
                        st.executed /\ st.lower = 3 /\ st.cap = 3
MetricPublication == audit.kind = "commit" /\ audit.before.policy /\ audit.at = 1 =>
                     st.evaluated /\ st.cap = IF audit.before.target = 2 THEN audit.before.cap ELSE CASE input = "twoHigh" -> 3
                                                [] input = "fifteenLow" -> 1
                                                [] OTHER -> audit.before.cap
ActivityMatches == audit.kind = "commit" =>
                   st.moves = audit.before.moves + (IF st.cap # audit.before.cap THEN 1 ELSE 0)
PeerAndDimension == st.peer = 2 /\ st.otherDim = 2
DeregisterKeepsTable == audit.kind = "remove" => st.cap = audit.before.cap /\
                        st.moves = audit.before.moves /\ st.target = 0 /\ ~st.policy /\ ~st.scheduled
=============================================================================
