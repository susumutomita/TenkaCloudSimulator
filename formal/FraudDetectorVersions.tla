------------------------ MODULE FraudDetectorVersions ------------------------
EXTENDS Naturals, FiniteSets
\* One detector of one Region: two rule versions, two detector versions, the
\* documented status changes, deletion guards and rule evaluation.
VARIABLES rules, status, uses, mode, prior, permit, moved, removed, outcome
vars == <<rules,status,uses,mode,prior,permit,moved,removed,outcome>>
Rules == {1,2}
Versions == {1,2}
Statuses == {"absent","DRAFT","ACTIVE","INACTIVE"}
Modes == {"FIRST_MATCHED","ALL_MATCHED"}
NoOutcome == [version |-> 0, truth |-> {}, matched |-> {}]
State == [rules |-> rules, status |-> status, uses |-> uses, mode |-> mode]
Held(r) == \E v \in Versions : status[v] \in {"ACTIVE","INACTIVE"} /\ r \in uses[v]
Min(S) == CHOOSE x \in S : \A y \in S : x <= y

Init == /\ rules={} /\ status=[v \in Versions |-> "absent"] /\ uses=[v \in Versions |-> {}]
        /\ mode=[v \in Versions |-> "FIRST_MATCHED"] /\ prior=State /\ permit=TRUE
        /\ moved = <<"none","none">> /\ removed="none" /\ outcome=NoOutcome

\* Every write records the state before it; a refused write changes nothing.
Write(ok,r2,s2,u2,m2) ==
  /\ prior'=State /\ permit'=ok /\ outcome'=NoOutcome
  /\ rules'=(IF ok THEN r2 ELSE rules) /\ status'=(IF ok THEN s2 ELSE status)
  /\ uses'=(IF ok THEN u2 ELSE uses) /\ mode'=(IF ok THEN m2 ELSE mode)

CreateRule(r,allowed) ==
  /\ Write(allowed /\ r \notin rules, rules \cup {r}, status, uses, mode)
  /\ UNCHANGED <<moved,removed>>
DeleteRule(r,allowed) ==
  /\ Write(allowed /\ r \in rules /\ ~Held(r), rules \ {r}, status, uses, mode)
  /\ UNCHANGED <<moved,removed>>
CreateVersion(v,S,m,allowed) ==
  /\ Write(allowed /\ status[v]="absent" /\ S # {} /\ S \subseteq rules,
           rules, [status EXCEPT ![v]="DRAFT"], [uses EXCEPT ![v]=S], [mode EXCEPT ![v]=m])
  /\ UNCHANGED <<moved,removed>>
SetStatus(v,to,allowed) ==
  LET from == status[v]
      documented == <<from,to>> \in {<<"DRAFT","ACTIVE">>,<<"ACTIVE","INACTIVE">>,<<"INACTIVE","ACTIVE">>}
      ok == allowed /\ documented /\ (to="ACTIVE" => uses[v] \subseteq rules)
      next == [w \in Versions |-> IF w=v THEN to ELSE IF to="ACTIVE" /\ status[w]="ACTIVE" THEN "INACTIVE" ELSE status[w]]
  IN /\ Write(ok, rules, next, uses, mode)
     /\ moved'=(IF ok THEN <<from,to>> ELSE moved) /\ UNCHANGED removed
DeleteVersion(v,allowed) ==
  LET ok == allowed /\ status[v] \in {"DRAFT","INACTIVE"}
  IN /\ Write(ok, rules, [status EXCEPT ![v]="absent"], [uses EXCEPT ![v]={}], mode)
     /\ removed'=(IF ok THEN status[v] ELSE removed) /\ UNCHANGED moved

\* A prediction reads one version; truth is the set of its rules whose
\* expression is true for the event. Rules are evaluated in ascending order.
Predict(v,truth) ==
  LET hit == truth \cap uses[v]
  IN /\ status[v] # "absent" /\ uses[v] \subseteq rules
     /\ outcome'=[version |-> v, truth |-> hit,
                  matched |-> IF hit={} THEN {} ELSE IF mode[v]="FIRST_MATCHED" THEN {Min(hit)} ELSE hit]
     /\ UNCHANGED <<rules,status,uses,mode,prior,permit,moved,removed>>

Next == \/ \E r \in Rules, a \in BOOLEAN : CreateRule(r,a) \/ DeleteRule(r,a)
        \/ \E v \in Versions, S \in SUBSET Rules, m \in Modes, a \in BOOLEAN : CreateVersion(v,S,m,a)
        \/ \E v \in Versions, to \in {"DRAFT","ACTIVE","INACTIVE"}, a \in BOOLEAN : SetStatus(v,to,a)
        \/ \E v \in Versions, a \in BOOLEAN : DeleteVersion(v,a)
        \/ \E v \in Versions, truth \in SUBSET Rules : Predict(v,truth)

TypeOK == /\ rules \subseteq Rules /\ status \in [Versions -> Statuses] /\ uses \in [Versions -> SUBSET Rules]
          /\ mode \in [Versions -> Modes] /\ permit \in BOOLEAN
OneActive == Cardinality({v \in Versions : status[v]="ACTIVE"}) <= 1
HeldRulesExist == \A v \in Versions : status[v] \in {"ACTIVE","INACTIVE"} => uses[v] \subseteq rules
VersionHasRule == \A v \in Versions : status[v] # "absent" => uses[v] # {}
DocumentedStatusChange == moved \in {<<"none","none">>,<<"DRAFT","ACTIVE">>,<<"ACTIVE","INACTIVE">>,<<"INACTIVE","ACTIVE">>}
ActiveVersionKept == removed # "ACTIVE"
RefusedWriteFrame == ~permit => State=prior
EvaluatedRulesExist == outcome.version # 0 => uses[outcome.version] \subseteq rules
FirstMatchedStops == (outcome.version # 0 /\ mode[outcome.version]="FIRST_MATCHED") =>
   outcome.matched = IF outcome.truth={} THEN {} ELSE {Min(outcome.truth)}
AllMatchedComplete == (outcome.version # 0 /\ mode[outcome.version]="ALL_MATCHED") => outcome.matched=outcome.truth
=============================================================================
