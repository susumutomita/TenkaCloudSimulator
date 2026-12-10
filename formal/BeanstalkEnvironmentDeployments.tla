------------------- MODULE BeanstalkEnvironmentDeployments -------------------
EXTENDS Naturals
VARIABLES clock, op, started, version, before, last, legit, pre, preStatus, peer
vars == <<clock,op,started,version,before,last,legit,pre,preStatus,peer>>
Window == 2
Done == clock >= started + Window
Status == CASE op="none" -> "none"
            [] op="terminate" /\ Done -> "Terminated"
            [] op="terminate" -> "Terminating"
            [] op="update" /\ ~Done -> "Updating"
            [] op="launch" /\ ~Done -> "Launching"
            [] OTHER -> "Ready"
Health == IF Status="Ready" THEN "Red" ELSE "Grey"
FailureVisible == clock >= started + Window
ListedByDefault == Status \notin {"none","Terminated"}
Snapshot == <<op,started,version>>

Init == /\ clock=0 /\ op="none" /\ started=0 /\ version="none" /\ before="none"
        /\ last="none" /\ legit=TRUE /\ pre = <<"none",0,"none">> /\ preStatus="none" /\ peer="base"

Tick == /\ clock < 4 /\ clock'=clock+1
        /\ UNCHANGED <<op,started,version,before,last,legit,pre,preStatus,peer>>

Create(permit,valid,v) ==
  /\ op="none"
  /\ pre'=Snapshot /\ preStatus'=Status /\ legit'=(permit /\ valid)
  /\ IF permit /\ valid
        THEN /\ op'="launch" /\ started'=clock /\ version'=v /\ last'="accepted"
        ELSE /\ UNCHANGED <<op,started,version>> /\ last'="refused"
  /\ UNCHANGED <<clock,before,peer>>

Update(permit,valid,v) ==
  /\ op # "none"
  /\ pre'=Snapshot /\ preStatus'=Status /\ legit'=(permit /\ valid)
  /\ IF permit /\ valid /\ Status="Ready"
        THEN /\ op'="update" /\ started'=clock /\ before'=version /\ version'=version /\ last'="accepted"
        ELSE /\ UNCHANGED <<op,started,before,version>> /\ last'="refused"
  /\ UNCHANGED <<clock,peer>>

Terminate(permit) ==
  /\ op # "none"
  /\ pre'=Snapshot /\ preStatus'=Status /\ legit'=permit
  /\ IF permit /\ Status="Ready"
        THEN /\ op'="terminate" /\ started'=clock /\ last'="accepted"
        ELSE /\ UNCHANGED <<op,started>> /\ last'="refused"
  /\ UNCHANGED <<clock,version,before,peer>>

Next == Tick
        \/ (\E p,v \in BOOLEAN, x \in {"v1","v2"} : Create(p,v,x))
        \/ (\E p,v \in BOOLEAN, x \in {"v1","v2"} : Update(p,v,x))
        \/ (\E p \in BOOLEAN : Terminate(p))
        \/ UNCHANGED vars

TypeOK == /\ clock \in 0..4 /\ op \in {"none","launch","update","terminate"}
          /\ last \in {"none","accepted","refused"} /\ legit \in BOOLEAN /\ version \in {"none","v1","v2"}
NeverHealthy == op # "none" => Health # "Green"
FailedUpdateKeepsVersion == (op="update") => version=before
RefusedFrame == last="refused" => Snapshot=pre
OnlyReadyChanges == (last="accepted" /\ pre[1] # "none") => preStatus="Ready"
OnlyLegitimateChanges == last="accepted" => legit
FailureNotEarly == (op \in {"launch","update"} /\ clock < started + Window) => ~FailureVisible
TerminatedUnlisted == Status="Terminated" => ~ListedByDefault
RegionIsolation == peer="base"
=============================================================================
