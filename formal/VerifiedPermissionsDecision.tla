------------------------ MODULE VerifiedPermissionsDecision ------------------------
EXTENDS Naturals, FiniteSets
VARIABLES phase, stored, snapshot, effect, status, last, decision, determining, errs
vars == <<phase,stored,snapshot,effect,status,last,decision,determining,errs>>
Ids == {1,2}
Effects == {"Permit","Forbid"}
Outcomes == {"sat","unsat","err"}
Init == /\ phase="open" /\ stored={} /\ snapshot={} /\ effect=[p \in Ids |-> "Permit"]
        /\ status=[p \in Ids |-> "unsat"] /\ last="none"
        /\ decision="DENY" /\ determining={} /\ errs={}

\* A policy inside the documented Cedar subset is stored; any other policy is refused and nothing changes.
Create(p,e,inSubset) ==
  /\ phase="open" /\ p \notin stored
  /\ snapshot'=stored
  /\ IF inSubset THEN /\ stored'=stored \cup {p} /\ effect'=[effect EXCEPT ![p]=e] /\ last'="created"
                 ELSE /\ UNCHANGED <<stored,effect>> /\ last'="refused"
  /\ UNCHANGED <<phase,status,decision,determining,errs>>

\* One request is evaluated against every stored policy; each policy is satisfied, unsatisfied or raises an error.
Evaluate(st) ==
  LET forbids == {p \in stored : effect[p]="Forbid" /\ st[p]="sat"}
      permits == {p \in stored : effect[p]="Permit" /\ st[p]="sat"}
  IN /\ phase="open" /\ phase'="decided"
     /\ status'=st
     /\ decision'=IF forbids # {} THEN "DENY" ELSE IF permits # {} THEN "ALLOW" ELSE "DENY"
     /\ determining'=IF forbids # {} THEN forbids ELSE permits
     /\ errs'={p \in stored : st[p]="err"}
     /\ UNCHANGED <<stored,snapshot,effect,last>>

Next == (\E p \in Ids, e \in Effects, b \in BOOLEAN : Create(p,e,b))
        \/ (\E st \in [Ids -> Outcomes] : Evaluate(st))
        \/ UNCHANGED vars

TypeOK == /\ phase \in {"open","decided"} /\ stored \subseteq Ids /\ decision \in {"ALLOW","DENY"}
          /\ determining \subseteq stored /\ errs \subseteq stored
RefusedStoresNothing == last="refused" => stored=snapshot
ForbidOverridesPermit == phase="decided" =>
  ((\E p \in stored : effect[p]="Forbid" /\ status[p]="sat") => decision="DENY")
AllowNeedsSatisfiedPermit == (phase="decided" /\ decision="ALLOW") =>
  (determining # {} /\ \A p \in determining : effect[p]="Permit" /\ status[p]="sat")
DefaultDeny == (phase="decided" /\ ~(\E p \in stored : status[p]="sat")) =>
  (decision="DENY" /\ determining={})
DeterminingPoliciesSatisfied == phase="decided" => \A p \in determining : status[p]="sat"
ErrorsNeverDetermine == phase="decided" => (determining \cap errs = {})
ErrorsReported == phase="decided" => errs = {p \in stored : status[p]="err"}
ForbidsDetermine == (phase="decided" /\ (\E p \in stored : effect[p]="Forbid" /\ status[p]="sat")) =>
  determining = {p \in stored : effect[p]="Forbid" /\ status[p]="sat"}
=============================================================================
