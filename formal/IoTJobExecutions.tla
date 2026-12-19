------------------------- MODULE IoTJobExecutions -------------------------
EXTENDS Naturals, FiniteSets
\* Two things that can be deleted and created again once, two static thing
\* groups, a group limit, versions bounded by MaxVer, and one SNAPSHOT job whose executions devices move
\* through the documented states. Every request carries an independent
\* authorization outcome; a refused request must change nothing.
CONSTANTS MaxGroups, MaxGen, MaxVer
VARIABLES live, gen, members, job, exec, targeted, before, lastOp
vars == <<live, gen, members, job, exec, targeted, before, lastOp>>
Things == {"t1", "t2"}
Groups == {"g1", "g2"}
Statuses == {"QUEUED", "IN_PROGRESS", "SUCCEEDED", "FAILED", "REJECTED", "CANCELED"}
Terminal == {"SUCCEEDED", "FAILED", "REJECTED", "CANCELED"}
\* "Job execution states": statuses a device sets, from the states listed.
DeviceMoves == {<<"QUEUED", "IN_PROGRESS">>, <<"IN_PROGRESS", "IN_PROGRESS">>,
                <<"IN_PROGRESS", "SUCCEEDED">>, <<"IN_PROGRESS", "FAILED">>, <<"IN_PROGRESS", "REJECTED">>}
None == [st |-> "NONE", inc |-> 0, ver |-> 0]
Op(k, t, force, from, to, a) == [k |-> k, t |-> t, force |-> force, from |-> from, to |-> to, a |-> a]
State == <<live, gen, members, job, exec, targeted>>

Init == /\ live = [t \in Things |-> TRUE] /\ gen = [t \in Things |-> 0]
        /\ members = {} /\ job = "NONE" /\ exec = [t \in Things |-> None]
        /\ targeted = {} /\ before = <<live, gen, {}, "NONE", exec, {}>>
        /\ lastOp = Op("none", "-", FALSE, "-", "-", TRUE)

Keep == before' = State

\* A thing that has an execution is pending when its execution is QUEUED or
\* IN_PROGRESS and the execution belongs to the thing's current incarnation.
Pending(t) == exec[t].st \in {"QUEUED", "IN_PROGRESS"} /\ live[t] /\ exec[t].inc = gen[t]

Refuse(k) == /\ Keep /\ lastOp' = Op("refused", k, FALSE, "-", "-", FALSE)
             /\ UNCHANGED <<live, gen, members, job, exec, targeted>>

\* Registry: deleting a thing ends its memberships; creating it again is a
\* new incarnation without memberships or executions.
DeleteThing(t) == /\ live[t] /\ Keep /\ lastOp' = Op("deleteThing", t, FALSE, "-", "-", TRUE)
                  /\ live' = [live EXCEPT ![t] = FALSE]
                  /\ members' = {m \in members : m[2] # t}
                  /\ UNCHANGED <<gen, job, exec, targeted>>
CreateThing(t) == /\ ~live[t] /\ gen[t] < MaxGen /\ Keep /\ lastOp' = Op("createThing", t, FALSE, "-", "-", TRUE)
                  /\ live' = [live EXCEPT ![t] = TRUE] /\ gen' = [gen EXCEPT ![t] = @ + 1]
                  /\ UNCHANGED <<members, job, exec, targeted>>

AddMember(g, t, allow) ==
  IF ~allow \/ ~live[t] THEN Refuse("add")
  ELSE /\ Keep /\ lastOp' = Op("add", t, FALSE, "-", "-", allow)
       /\ IF <<g, t>> \in members \/ Cardinality({m \in members : m[2] = t}) >= MaxGroups
            THEN members' = members
            ELSE members' = members \cup {<<g, t>>}
       /\ UNCHANGED <<live, gen, job, exec, targeted>>

\* CreateJob resolves its targets once: things named directly and the live
\* members of the named groups at that moment.
CreateJob(direct, groups, allow) ==
  LET named == {t \in direct : live[t]} \cup {t \in Things : \E g \in groups : <<g, t>> \in members}
  IN IF ~allow \/ job # "NONE" \/ \E t \in direct : ~live[t] THEN Refuse("createJob")
     ELSE /\ Keep /\ lastOp' = Op("createJob", "-", FALSE, "-", "-", allow)
          /\ job' = "IN_PROGRESS" /\ targeted' = named
          /\ exec' = [t \in Things |-> IF (t \in direct /\ live[t]) \/ (\E g \in groups : <<g, t>> \in members) THEN [st |-> "QUEUED", inc |-> gen[t], ver |-> 1] ELSE None]
          /\ UNCHANGED <<live, gen, members>>

Bump(t, st) == [exec EXCEPT ![t] = [st |-> st, inc |-> @.inc, ver |-> @.ver + 1]]

\* CancelJob cancels QUEUED executions, and IN_PROGRESS ones only with force.
CancelJob(force, allow) ==
  IF ~allow \/ job # "IN_PROGRESS" \/ ~(\E t \in Things : Pending(t)) THEN Refuse("cancelJob")
  ELSE /\ Keep /\ lastOp' = Op("cancelJob", "-", force, "-", "-", allow)
       /\ job' = "CANCELED"
       /\ exec' = [t \in Things |-> IF Pending(t) /\ (exec[t].st = "QUEUED" \/ force)
                                     THEN [st |-> "CANCELED", inc |-> exec[t].inc, ver |-> exec[t].ver + 1]
                                     ELSE exec[t]]
       /\ UNCHANGED <<live, gen, members, targeted>>

CancelExecution(t, force, allow) ==
  IF ~allow \/ ~Pending(t) \/ (exec[t].st = "IN_PROGRESS" /\ ~force) THEN Refuse("cancelExec")
  ELSE /\ Keep /\ lastOp' = Op("cancelExec", t, force, exec[t].st, "CANCELED", allow)
       /\ exec' = Bump(t, "CANCELED")
       /\ UNCHANGED <<live, gen, members, job, targeted>>

\* UpdateJobExecution by the device of thing t.
Device(t, to, allow) ==
  exec[t].ver < MaxVer /\
  IF ~allow \/ ~live[t] \/ exec[t].st = "NONE" \/ exec[t].inc # gen[t] \/ <<exec[t].st, to>> \notin DeviceMoves
    THEN Refuse("device")
    ELSE /\ Keep /\ lastOp' = Op("device", t, FALSE, exec[t].st, to, allow)
         /\ exec' = Bump(t, to)
         /\ UNCHANGED <<live, gen, members, job, targeted>>

DeleteJob(force, allow) ==
  IF ~allow \/ job = "NONE" \/ (job = "IN_PROGRESS" /\ (\E t \in Things : Pending(t)) /\ ~force) THEN Refuse("deleteJob")
  ELSE /\ Keep /\ lastOp' = Op("deleteJob", "-", force, "-", "-", allow)
       /\ job' = "NONE" /\ exec' = [t \in Things |-> None] /\ targeted' = {}
       /\ UNCHANGED <<live, gen, members>>

Next == \/ \E t \in Things : DeleteThing(t) \/ CreateThing(t)
        \/ \E g \in Groups, t \in Things, a \in BOOLEAN : AddMember(g, t, a)
        \* One job is targeted at t1 directly and/or at the members of g1.
        \/ \E d \in {{}, {"t1"}}, gs \in {{}, {"g1"}}, a \in BOOLEAN : CreateJob(d, gs, a)
        \* Authorization is modeled on the membership, job creation and device
        \* actions; cancel and delete keep only their state guards.
        \/ \E f \in BOOLEAN : CancelJob(f, TRUE) \/ DeleteJob(f, TRUE)
        \/ \E t \in Things, f \in BOOLEAN : CancelExecution(t, f, TRUE)
        \* FAILED and REJECTED follow the same rules as SUCCEEDED; one stands for them.
        \/ \E t \in Things, s \in {"IN_PROGRESS", "SUCCEEDED"}, a \in BOOLEAN : Device(t, s, a)

Spec == Init /\ [][Next]_vars

TypeOK == /\ live \in [Things -> BOOLEAN] /\ gen \in [Things -> 0..MaxGen]
          /\ members \subseteq Groups \X Things /\ job \in {"NONE", "IN_PROGRESS", "CANCELED"}
          /\ \A t \in Things : exec[t] = None \/ (exec[t].st \in Statuses /\ exec[t].inc \in 0..MaxGen /\ exec[t].ver >= 1)
          /\ targeted \subseteq Things

\* A refused request changes nothing.
RefusedFrame == lastOp.k = "refused" => before = State

\* Only a thing resolved as a target when the job was created has an execution.
TargetedOnly == \A t \in Things : exec[t] # None => t \in targeted

\* Every state change was authorized.
AuthorizedOnly == lastOp.k # "refused" => lastOp.a

\* Memberships name only live things.
MembersLive == \A m \in members : live[m[2]]

\* A thing belongs to at most MaxGroups groups.
GroupLimit == \A t \in Things : Cardinality({m \in members : m[2] = t}) <= MaxGroups

\* A device changes only its own current execution, along a documented move.
DeviceMovesOnly == lastOp.k = "device" =>
                     /\ <<lastOp.from, lastOp.to>> \in DeviceMoves
                     /\ before[5][lastOp.t].inc = before[2][lastOp.t]

\* A terminal execution keeps its status until it is deleted.
TerminalStable == \A t \in Things : before[5][t].st \in Terminal /\ exec[t] # None => exec[t].st = before[5][t].st

\* An IN_PROGRESS execution is canceled only with force.
ForceToCancelInProgress == lastOp.k \in {"cancelJob", "cancelExec"} /\ ~lastOp.force =>
                             \A t \in Things : before[5][t].st = "IN_PROGRESS" => exec[t].st = "IN_PROGRESS"

\* Every change of an execution increments its version by one.
VersionStep == \A t \in Things : exec[t] # None /\ before[5][t] # None /\ exec[t] # before[5][t] =>
                 exec[t].ver = before[5][t].ver + 1
==============================================================================
