------------------- MODULE BeanstalkEnvironmentDeployments -------------------
EXTENDS Naturals
VARIABLES clock, op, started, version, before, last, legit, pre, preStatus,
          events, reported, visible, obs, peer, peerPre, lastRegion
vars == <<clock,op,started,version,before,last,legit,pre,preStatus,events,reported,visible,obs,peer,peerPre,lastRegion>>
Window == 2
Done == clock >= started + Window
Status == CASE op="none" -> "none"
            [] op="terminate" /\ Done -> "Terminated"
            [] op="terminate" -> "Terminating"
            [] op="update" /\ ~Done -> "Updating"
            [] op="launch" /\ ~Done -> "Launching"
            [] OTHER -> "Ready"
Snapshot == <<op,started,version,events>>
Evt(at,sev) == [at |-> at, sev |-> sev]

Init == /\ clock=0 /\ op="none" /\ started=0 /\ version="none" /\ before="none"
        /\ last="none" /\ legit=TRUE /\ pre = <<"none",0,"none",{}>> /\ preStatus="none"
        /\ events={} /\ reported=[status |-> "none", health |-> "Grey"] /\ visible={}
        /\ obs=[status |-> "none", listed |-> FALSE]
        /\ peer="none" /\ peerPre="none" /\ lastRegion="main"

Tick == /\ clock < 4 /\ clock'=clock+1
        /\ UNCHANGED <<op,started,version,before,last,legit,pre,preStatus,events,reported,visible,obs,peer,peerPre,lastRegion>>

Create(permit,valid,v) ==
  /\ op="none"
  /\ pre'=Snapshot /\ preStatus'=Status /\ legit'=(permit /\ valid)
  /\ IF permit /\ valid
        THEN /\ op'="launch" /\ started'=clock /\ version'=v /\ last'="accepted"
             /\ events'=events \cup {Evt(clock,"INFO"), Evt(clock+Window,"ERROR")}
        ELSE /\ UNCHANGED <<op,started,version,events>> /\ last'="refused"
  /\ lastRegion'="main" /\ peerPre'=peer /\ peer'=peer /\ UNCHANGED <<clock,before,reported,visible,obs>>

Update(permit,valid,v) ==
  /\ op # "none"
  /\ pre'=Snapshot /\ preStatus'=Status /\ legit'=(permit /\ valid)
  /\ IF permit /\ valid /\ Status="Ready"
        THEN /\ op'="update" /\ started'=clock /\ before'=version /\ version'=version /\ last'="accepted"
             /\ events'=events \cup {Evt(clock,"INFO"), Evt(clock+Window,"ERROR")}
        ELSE /\ UNCHANGED <<op,started,before,version,events>> /\ last'="refused"
  /\ lastRegion'="main" /\ peerPre'=peer /\ UNCHANGED <<peer,clock,reported,visible,obs>>

Terminate(permit) ==
  /\ op # "none"
  /\ pre'=Snapshot /\ preStatus'=Status /\ legit'=permit
  /\ IF permit /\ Status="Ready"
        THEN /\ op'="terminate" /\ started'=clock /\ last'="accepted"
             /\ events'=events \cup {Evt(clock,"INFO"), Evt(clock+Window,"INFO")}
        ELSE /\ UNCHANGED <<op,started,events>> /\ last'="refused"
  /\ lastRegion'="main" /\ peerPre'=peer /\ UNCHANGED <<peer,version,before,clock,reported,visible,obs>>

ReadHealth == /\ op # "none"
              /\ reported'=[status |-> Status, health |-> IF Status="Ready" THEN "Red" ELSE "Grey"]
              /\ UNCHANGED <<clock,op,started,version,before,last,legit,pre,preStatus,events,visible,obs,peer,peerPre,lastRegion>>

ListEvents == /\ visible'={e \in events : e.at <= clock}
              /\ UNCHANGED <<clock,op,started,version,before,last,legit,pre,preStatus,events,reported,obs,peer,peerPre,lastRegion>>

ListEnvironments == /\ obs'=[status |-> Status, listed |-> (Status \notin {"none","Terminated"})]
                    /\ UNCHANGED <<clock,op,started,version,before,last,legit,pre,preStatus,events,reported,visible,peer,peerPre,lastRegion>>

PeerCreate == /\ peer="none" /\ peer'="launch" /\ peerPre'=peer /\ lastRegion'="peer"
              /\ UNCHANGED <<clock,op,started,version,before,last,legit,pre,preStatus,events,reported,visible,obs>>

Next == Tick \/ ReadHealth \/ ListEvents \/ ListEnvironments \/ PeerCreate
        \/ (\E p,v \in BOOLEAN, x \in {"v1","v2"} : Create(p,v,x))
        \/ (\E p,v \in BOOLEAN, x \in {"v1","v2"} : Update(p,v,x))
        \/ (\E p \in BOOLEAN : Terminate(p))
        \/ UNCHANGED vars

TypeOK == /\ clock \in 0..4 /\ op \in {"none","launch","update","terminate"}
          /\ last \in {"none","accepted","refused"} /\ legit \in BOOLEAN /\ version \in {"none","v1","v2"}
          /\ lastRegion \in {"main","peer"} /\ peer \in {"none","launch"}
NeverHealthy == reported.health # "Green"
FailedUpdateKeepsVersion == (op="update") => version=before
RefusedFrame == last="refused" => Snapshot=pre
OnlyReadyChanges == (last="accepted" /\ pre[1] # "none") => preStatus="Ready"
OnlyLegitimateChanges == last="accepted" => legit
FailureNotEarly == \A e \in visible : e.at <= clock
TerminatedUnlisted == obs.listed => obs.status # "Terminated"
FailureAtWindowEnd == op # "none" => Evt(started+Window, IF op="terminate" THEN "INFO" ELSE "ERROR") \in events
RegionIsolation == lastRegion="main" => peer=peerPre
\* The status leaves Launching, Updating or Terminating exactly when the outcome
\* event of the request becomes due, stated over the events, not over Done.
StatusChangesAtWindowEnd == op # "none" =>
  ((Status \in {"Ready","Terminated"}) <=> (\E e \in events : e.at = started + Window /\ e.at <= clock))
\* An accepted request records its start event and its one outcome event, nothing else.
OnlyStartAndOutcomeEvents == last="accepted" =>
  events = pre[4] \cup {Evt(started,"INFO"), Evt(started+Window, IF op="terminate" THEN "INFO" ELSE "ERROR")}
=============================================================================
