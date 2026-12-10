------------------------------ MODULE MQBrokerLifecycle ------------------------------
EXTENDS Naturals
VARIABLES clock, phase, since, ver, pend, cfg, overlap, op, ok, prior, priorState, seen
vars == <<clock,phase,since,ver,pend,cfg,overlap,op,ok,prior,priorState,seen>>
Delay == 2
Last == 6
Done == clock - since >= Delay
\* The lifecycle state is a function of the stored phase and the clock; no timer writes it.
Reported == CASE phase="creating" -> IF Done THEN "RUNNING" ELSE "CREATING"
              [] phase="rebooting" -> IF Done THEN "RUNNING" ELSE "REBOOTING"
              [] phase="deleting" -> IF Done THEN "GONE" ELSE "DELETING"
              [] phase="none" -> "GONE"
              [] OTHER -> "RUNNING"
Snapshot == <<phase,since,ver,pend,cfg>>
Init == /\ clock=0 /\ phase="none" /\ since=0 /\ ver="v1" /\ pend=FALSE /\ cfg=TRUE
        /\ overlap=FALSE /\ op="none" /\ ok=TRUE /\ prior = <<"none",0,"v1",FALSE,TRUE>>
        /\ priorState="GONE" /\ seen="GONE"

Tick == /\ clock < Last /\ clock'=clock+1 /\ op'="tick"
        /\ UNCHANGED <<phase,since,ver,pend,cfg,overlap,ok,prior,priorState,seen>>

Create == /\ Reported="GONE" /\ cfg
          /\ phase'="creating" /\ since'=clock /\ ver'="v1" /\ pend'=FALSE
          /\ overlap'=FALSE /\ op'="create" /\ ok'=TRUE /\ prior'=Snapshot /\ priorState'=Reported
          /\ UNCHANGED <<clock,cfg,seen>>

Write(k) ==
  LET accepted == Reported="RUNNING"
  IN /\ phase # "none" /\ Reported # "GONE"
     /\ op'=k /\ ok'=accepted /\ prior'=Snapshot /\ priorState'=Reported
     /\ phase'=IF ~accepted THEN phase ELSE CASE k="reboot" -> "rebooting" [] k="delete" -> "deleting" [] OTHER -> phase
     /\ since'=IF accepted /\ k # "update" THEN clock ELSE since
     /\ ver'=IF accepted /\ k="reboot" /\ pend THEN "v2" ELSE ver
     /\ pend'=IF accepted /\ k="update" THEN TRUE ELSE IF accepted /\ k="reboot" THEN FALSE ELSE pend
     /\ UNCHANGED <<clock,cfg,overlap,seen>>

DeleteConfiguration ==
  LET inUse == phase # "none" /\ Reported # "GONE"
  IN /\ cfg /\ ~inUse /\ cfg'=FALSE /\ op'="deleteConfig" /\ ok'=TRUE /\ prior'=Snapshot /\ priorState'=Reported
     /\ UNCHANGED <<clock,phase,since,ver,pend,overlap,seen>>

Read == /\ op'="read" /\ seen'=Reported /\ ok'=TRUE /\ prior'=Snapshot /\ priorState'=Reported
        /\ UNCHANGED <<clock,phase,since,ver,pend,cfg,overlap>>

Next == Tick \/ Create \/ Write("update") \/ Write("reboot") \/ Write("delete") \/ DeleteConfiguration \/ Read \/ UNCHANGED vars
TypeOK == /\ phase \in {"none","creating","running","rebooting","deleting"} /\ ver \in {"v1","v2"}
          /\ pend \in BOOLEAN /\ cfg \in BOOLEAN /\ clock \in 0..Last /\ since \in 0..Last
WriteOnlyWhenRunning == (op \in {"update","reboot","delete"} /\ ok) => priorState="RUNNING"
RefusedWriteFrame == (op \in {"update","reboot","delete"} /\ ~ok) => Snapshot = prior
PendingAppliedAtReboot ==
  /\ ((op="update" /\ ok) => (ver = prior[3] /\ pend))
  /\ ((op="reboot" /\ ok) => (pend = FALSE /\ ver = IF prior[4] THEN "v2" ELSE prior[3]))
NameReuseAfterDeletion == overlap = FALSE
ReadMatchesClock == op="read" => seen = Reported
ConfigurationInUse == (phase # "none" /\ Reported # "GONE") => cfg
=====================================================================================
