----------------------- MODULE StandaloneAccountProfile -----------------------
EXTENDS Naturals
VARIABLES phase, legacy, date, profile, prior, op, permit, shown, peer
vars == <<phase,legacy,date,profile,prior,op,permit,shown,peer>>
Baseline == [name |-> "local", contact |-> "withOptional", billing |-> 1, security |-> 1]
Operations == {"rename","replaceContact","deleteSecurity"}
PhaseSet == {"init","ready","finished","seen"}
Init == /\ phase="init" /\ legacy \in BOOLEAN /\ date="absent" /\ profile=Baseline
        /\ prior=Baseline /\ op="none" /\ permit=FALSE /\ shown="absent" /\ peer=Baseline

Open == /\ phase="init" /\ phase'="ready"
        /\ date'=IF legacy THEN "absent" ELSE "provisioned"
        /\ UNCHANGED <<legacy,profile,prior,op,permit,shown,peer>>

Change(k,official,alias,valid,durable,snapshot) ==
  LET isAlternate == k="deleteSecurity"
      active == official="allow" \/ (isAlternate /\ alias="allow")
      denied == official="deny" \/ (isAlternate /\ alias="deny")
      ok == active /\ ~denied /\ valid /\ durable /\ (~isAlternate \/ snapshot)
      next == CASE k="rename" -> [profile EXCEPT !.name="renamed"]
                [] k="replaceContact" -> [profile EXCEPT !.contact="withoutOptional"]
                [] OTHER -> [profile EXCEPT !.security=0]
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=profile /\ op'=k
     /\ permit'=(active /\ ~(official="deny" \/ (isAlternate /\ alias="deny")) /\ valid /\ durable /\ (k # "deleteSecurity" \/ snapshot))
     /\ profile'=IF ok THEN next ELSE profile
     /\ UNCHANGED <<date,legacy,shown,peer>>

Read(local) == /\ phase="finished" /\ phase'="seen"
               /\ shown'=IF local THEN profile.name ELSE "absent"
               /\ op'=IF local THEN "localRead" ELSE "foreignRead"
               /\ UNCHANGED <<date,legacy,prior,profile,permit,peer>>
Reopen == /\ phase="finished" /\ phase'="ready" /\ prior'=profile
          /\ UNCHANGED <<date,legacy,profile,op,permit,shown,peer>>
Next == Open \/ (\E k \in Operations, a,b \in {"allow","deny","implicit"}, v,d,s \in BOOLEAN :
                     Change(k,a,b,v,d,s))
             \/ (\E l \in BOOLEAN : Read(l)) \/ Reopen \/ UNCHANGED vars
TypeOK == /\ phase \in PhaseSet /\ legacy \in BOOLEAN /\ permit \in BOOLEAN
          /\ date \in {"absent","provisioned"}
CreationHistory == phase # "init" => date = IF legacy THEN "absent" ELSE "provisioned"
FailedWriteFrame == (phase="finished" /\ ~permit) => profile=prior
NameOnly == (phase="finished" /\ permit /\ op="rename") =>
               profile=[prior EXCEPT !.name="renamed"]
CompleteReplacement == (phase="finished" /\ permit /\ op="replaceContact") =>
               profile=[prior EXCEPT !.contact="withoutOptional"]
OneAlternate == (phase="finished" /\ permit /\ op="deleteSecurity") =>
               profile=[prior EXCEPT !.security=0]
LocalRead == (phase="seen" /\ op="localRead") => shown=profile.name
PrivateRead == (phase="seen" /\ op="foreignRead") => shown="absent"
PeerFrame == peer=Baseline
=============================================================================
