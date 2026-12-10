---------------------- MODULE IncidentManagerRecords ----------------------
EXTENDS Naturals
VARIABLES phase, db, prior, op, permit
vars == <<phase,db,prior,op,permit>>
Empty == [set |-> FALSE, prot |-> FALSE, st1 |-> "none", st2 |-> "none",
          dd1 |-> "u", dd2 |-> "u", ev |-> 0]
Kinds == {"createSet","protect","start","resolve","reopen","addEvent","deleteSet"}
Init == /\ phase="init" /\ db=Empty /\ prior=Empty /\ op="none" /\ permit=FALSE

Open == /\ phase="init" /\ phase'="ready" /\ UNCHANGED <<db,prior,op,permit>>

Do(k, ok, d) ==
  LET dup == d # "u" /\ ((db.st1="open" /\ db.dd1=d) \/ (db.st2="open" /\ db.dd2=d))
      startOk == ok /\ db.set /\ (db.st1="none" \/ db.st2="none")
      allowed == CASE k="createSet" -> ok /\ ~db.set
                   [] k="protect" -> ok /\ db.set
                   [] k="start" -> startOk
                   [] k="resolve" -> ok /\ db.st1="open"
                   [] k="reopen" -> FALSE
                   [] k="addEvent" -> ok /\ db.st1 # "none" /\ db.ev<2
                   [] OTHER -> ok /\ db.set /\ ~db.prot
      started == IF db.st1="none" THEN [db EXCEPT !.st1="open", !.dd1=d]
                 ELSE [db EXCEPT !.st2="open", !.dd2=d]
      next == CASE k="createSet" -> [db EXCEPT !.set=TRUE]
                [] k="protect" -> [db EXCEPT !.prot=TRUE]
                [] k="start" -> IF dup THEN db ELSE started
                [] k="resolve" -> [db EXCEPT !.st1="resolved"]
                [] k="reopen" -> db
                [] k="addEvent" -> [db EXCEPT !.ev=db.ev+1]
                [] OTHER -> Empty
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=db
     /\ op'=IF k="start" /\ allowed /\ dup THEN "startAbsorbed" ELSE k
     /\ permit'=allowed
     /\ db'=IF allowed THEN next ELSE db

Reopen == /\ phase="finished" /\ phase'="ready" /\ prior'=db
          /\ UNCHANGED <<db,op,permit>>
Next == Open \/ (\E k \in Kinds, ok \in BOOLEAN, d \in {"a","b","u"} : Do(k,ok,d))
        \/ Reopen \/ UNCHANGED vars

TypeOK == /\ phase \in {"init","ready","finished"} /\ permit \in BOOLEAN
          /\ db.ev \in 0..2 /\ db.set \in BOOLEAN /\ db.prot \in BOOLEAN
          /\ db.st1 \in {"none","open","resolved"} /\ db.st2 \in {"none","open","resolved"}
NeedsReplicationSet == (db.st1 # "none" \/ db.st2 # "none") => db.set
OneOpenPerDedupe == ~(db.st1="open" /\ db.st2="open" /\ db.dd1=db.dd2 /\ db.dd1 # "u")
FailedWriteFrame == (phase="finished" /\ ~permit) => db=prior
AbsorbedStartChangesNothing == (phase="finished" /\ op="startAbsorbed") => db=prior
ResolvedStaysResolved == (phase="finished" /\ op # "deleteSet" /\ permit) =>
    ((prior.st1="resolved" => db.st1="resolved") /\ (prior.st2="resolved" => db.st2="resolved"))
DeleteClearsAllData == (phase="finished" /\ op="deleteSet" /\ permit) => db=Empty
ProtectionSurvivesDelete == (phase="finished" /\ op="deleteSet" /\ prior.prot) => db.set
EventsNeedIncident == db.ev>0 => db.st1 # "none"
=============================================================================
