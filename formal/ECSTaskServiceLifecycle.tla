------------------------- MODULE ECSTaskServiceLifecycle -------------------------
\* Native ECS services and the tasks that the simulator cannot run (issue
\* #112). Such a task is PROVISIONING for Window ticks and then STOPPED with
\* TaskFailedToStart; StopTask before then stops it as UserInitiated and drops
\* its tags. A service keeps desiredCount 0. DeleteCluster refuses while a
\* service is ACTIVE or a task has not stopped. The state of these tasks is
\* derived on read from stored times and the clock. The tasks that a background
\* worker runs in the contained interpreter are not in this model.
EXTENDS Naturals
CONSTANTS Tasks, Window, Retention, MaxClock, HasRuntime
NONE == 99
VARIABLES clock, cluster, task, svc, desired, phase, permit, prior, deletedLive, purgedVisible
vars == <<clock,cluster,task,svc,desired,phase,permit,prior,deletedLive,purgedVisible>>
Absent == [exists |-> FALSE, created |-> 0, failAt |-> 0, stopAt |-> NONE, tagged |-> FALSE, started |-> FALSE]
State == <<cluster,task,svc,desired>>

Stopped(t) == task[t].exists /\ (task[t].stopAt # NONE \/ clock >= task[t].failAt)
Status(t) == IF ~task[t].exists THEN "none"
             ELSE IF task[t].started THEN "RUNNING"
             ELSE IF Stopped(t) THEN "STOPPED" ELSE "PROVISIONING"
StopCode(t) == IF task[t].stopAt # NONE THEN "UserInitiated"
               ELSE IF task[t].exists /\ clock >= task[t].failAt THEN "TaskFailedToStart" ELSE "none"
StopTime(t) == IF task[t].stopAt # NONE THEN task[t].stopAt ELSE task[t].failAt
Visible(t) == task[t].exists /\ (~Stopped(t) \/ clock < StopTime(t) + Retention)
Live == svc = "ACTIVE" \/ \E t \in Tasks : task[t].exists /\ ~Stopped(t)

Init == /\ clock = 0 /\ cluster = "active" /\ task = [t \in Tasks |-> Absent]
        /\ svc = "none" /\ desired = 0 /\ phase = "idle" /\ permit = TRUE
        /\ prior = <<"active",[t \in Tasks |-> Absent],"none",0>>
        /\ deletedLive = FALSE /\ purgedVisible = FALSE

\* decided is the request's own allow/validity verdict, recorded apart from the
\* guard ok that decides whether the change is applied.
Begin(ok, decided, change) == /\ phase' = "done" /\ prior' = State /\ permit' = decided
                     /\ IF ok THEN change ELSE UNCHANGED <<cluster,task,svc,desired>>

RunTask(t, allowed, valid) ==
  /\ cluster = "active" /\ ~task[t].exists
  /\ LET permitted == valid /\ allowed IN Begin(allowed /\ valid, permitted,
       /\ task' = [task EXCEPT ![t] = [exists |-> TRUE, created |-> clock, failAt |-> clock + Window,
                                       stopAt |-> NONE, tagged |-> TRUE, started |-> HasRuntime]]
       /\ UNCHANGED <<cluster,svc,desired>>)
  /\ UNCHANGED <<clock,deletedLive,purgedVisible>>

StopTask(t, allowed) ==
  /\ Visible(t)
  /\ Begin(allowed, allowed,
       /\ task' = IF ~Stopped(t) THEN [task EXCEPT ![t].stopAt = clock, ![t].tagged = FALSE] ELSE task
       /\ UNCHANGED <<cluster,svc,desired>>)
  /\ UNCHANGED <<clock,deletedLive,purgedVisible>>

CreateService(allowed, count) ==
  /\ cluster = "active" /\ svc # "ACTIVE"
  /\ LET permitted == count = 0 /\ allowed IN Begin(allowed /\ count = 0, permitted, svc' = "ACTIVE" /\ desired' = count /\ UNCHANGED <<cluster,task>>)
  /\ UNCHANGED <<clock,deletedLive,purgedVisible>>

DeleteService(allowed) ==
  /\ svc = "ACTIVE"
  /\ Begin(allowed, allowed, svc' = "INACTIVE" /\ UNCHANGED <<cluster,task,desired>>)
  /\ UNCHANGED <<clock,deletedLive,purgedVisible>>

DeleteCluster(allowed) ==
  /\ cluster = "active"
  /\ LET ok == allowed /\ ~Live IN
     /\ Begin(ok, ok, /\ cluster' = "deleted" /\ task' = [t \in Tasks |-> Absent]
                  /\ svc' = "none" /\ desired' = 0)
     /\ deletedLive' = (deletedLive \/ (ok /\ Live))
  /\ UNCHANGED <<clock,purgedVisible>>

CreateCluster ==
  /\ cluster = "deleted" /\ cluster' = "active" /\ phase' = "idle"
  /\ UNCHANGED <<clock,task,svc,desired,permit,prior,deletedLive,purgedVisible>>

Purge(t) ==
  /\ task[t].exists /\ ~Visible(t)
  /\ task' = [task EXCEPT ![t] = Absent] /\ phase' = "idle"
  /\ purgedVisible' = (purgedVisible \/ Visible(t))
  /\ UNCHANGED <<clock,cluster,svc,desired,permit,prior,deletedLive>>

Tick == /\ clock < MaxClock /\ clock' = clock + 1 /\ phase' = "idle"
        /\ UNCHANGED <<cluster,task,svc,desired,permit,prior,deletedLive,purgedVisible>>

Next == \/ Tick \/ CreateCluster
        \/ \E t \in Tasks : Purge(t)
        \/ \E t \in Tasks, a, v \in BOOLEAN : RunTask(t, a, v)
        \/ \E t \in Tasks, a \in BOOLEAN : StopTask(t, a)
        \/ \E a \in BOOLEAN, c \in {0, 1} : CreateService(a, c)
        \/ \E a \in BOOLEAN : DeleteService(a) \/ DeleteCluster(a)

TypeOK == /\ clock \in 0..MaxClock /\ cluster \in {"active","deleted"}
          /\ svc \in {"none","ACTIVE","INACTIVE"} /\ desired \in {0, 1} /\ permit \in BOOLEAN
NeverRuns == \A t \in Tasks : Status(t) # "RUNNING"
StoppedHasCode == \A t \in Tasks : Status(t) = "STOPPED" => StopCode(t) \in {"UserInitiated","TaskFailedToStart"}
ProvisioningWindow == \A t \in Tasks : Status(t) = "PROVISIONING" => clock < task[t].created + Window
UserStopBeforeFailure == \A t \in Tasks : task[t].stopAt # NONE => task[t].stopAt < task[t].failAt
UserStopDropsTags == \A t \in Tasks : task[t].stopAt # NONE => ~task[t].tagged
DesiredZero == svc = "ACTIVE" => desired = 0
RefusalChangesNothing == (phase = "done" /\ ~permit) => State = prior
DeleteOnlyWhenIdle == ~deletedLive
PurgeOnlyExpired == ~purgedVisible
=============================================================================
