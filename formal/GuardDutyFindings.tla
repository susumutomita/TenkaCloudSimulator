---------------------------- MODULE GuardDutyFindings ----------------------------
EXTENDS Naturals, FiniteSets
VARIABLES phase, det, rule, fs, mem, clock, nextId, prior, permit, target
vars == <<phase,det,rule,fs,mem,clock,nextId,prior,permit,target>>
Regions == {"r1","r2"}
Types == {"low","high"}
Ids == 1..2
Accounts == {"self","a","b"}
Ret == 1
MaxClock == 2
Budget == 1
MemberCap == 1
Rules == {"none","archive"}
Auth == {"allow","deny"}
State == [det |-> det, rule |-> rule, fs |-> fs, mem |-> mem]

\* A finding is retained while it is younger than the retention period.
Live(r) == {f \in fs[r] : clock < f.born + Ret}
LiveIds(r) == {f.id : f \in Live(r)}
\* The archive rule stands for a suppression filter that matches High findings.
Suppressed(r,t) == rule[r] = "archive" /\ t = "high"

\* Requests are sent to r1. The peer Region r2 holds a detector with a finding,
\* a suppression rule and a member, which no request to r1 may change.
Peer == [id |-> 9, type |-> "high", born |-> 0, archived |-> TRUE, birthRule |-> TRUE, touched |-> FALSE, touchedAt |-> 0]
Init == /\ phase="ready" /\ det=[r \in Regions |-> r = "r2"] /\ rule=[r \in Regions |-> IF r = "r2" THEN "archive" ELSE "none"]
        /\ fs=[r \in Regions |-> IF r = "r2" THEN {Peer} ELSE {}] /\ mem=[r \in Regions |-> IF r = "r2" THEN {"a"} ELSE {}] /\ clock=0 /\ nextId=1
        /\ prior=[det |-> det, rule |-> rule, fs |-> fs, mem |-> mem] /\ permit=FALSE /\ target="r1"

Step(r,ok,newDet,newRule,newFs,newMem) ==
  /\ phase="ready" /\ phase'="finished" /\ prior'=State /\ target'=r /\ permit'=ok
  /\ det'=newDet /\ rule'=newRule /\ fs'=newFs /\ mem'=newMem

CreateDetector(r,a) ==
  LET ok == a="allow" /\ ~det[r]
      apply == a="allow" /\ ~det[r]
  IN /\ Step(r,ok,IF apply THEN [det EXCEPT ![r]=TRUE] ELSE det,rule,fs,mem) /\ UNCHANGED <<clock,nextId>>

DeleteDetector(r,a) ==
  LET ok == a="allow" /\ det[r]
      apply == a="allow" /\ det[r]
  IN /\ Step(r,ok,IF apply THEN [det EXCEPT ![r]=FALSE] ELSE det,
             IF apply THEN [rule EXCEPT ![r]="none"] ELSE rule,
             IF apply THEN [fs EXCEPT ![r]={}] ELSE fs,
             IF apply THEN [mem EXCEPT ![r]={}] ELSE mem)
     /\ UNCHANGED <<clock,nextId>>

SetRule(r,k,a) ==
  LET ok == a="allow" /\ det[r]
      apply == a="allow" /\ det[r]
      kept == fs[r]
  IN /\ Step(r,ok,det,IF apply THEN [rule EXCEPT ![r]=k] ELSE rule,
             IF apply THEN [fs EXCEPT ![r]=kept] ELSE fs,mem)
     /\ UNCHANGED <<clock,nextId>>

\* CreateSampleFindings: expired findings are removed in the same transaction,
\* the budget counts the retained findings, and suppression applies at birth.
Sample(r,t,a) ==
  LET new == [id |-> nextId, type |-> t, born |-> clock, archived |-> Suppressed(r,t),
              birthRule |-> rule[r]="archive", touched |-> FALSE, touchedAt |-> 0]
      ok == a="allow" /\ det[r] /\ nextId \in Ids /\ Cardinality(Live(r)) < Budget
      apply == a="allow" /\ det[r] /\ nextId \in Ids /\ Cardinality(Live(r)) < Budget
  IN /\ Step(r,ok,det,rule,IF apply THEN [fs EXCEPT ![r]=Live(r) \cup {new}] ELSE fs,mem)
     /\ nextId'=(IF apply THEN nextId+1 ELSE nextId) /\ UNCHANGED clock

\* ArchiveFindings/UnarchiveFindings: every listed ID is a retained finding of
\* the detector, or nothing changes.
Mark(r,S,v,a) ==
  LET ok == a="allow" /\ det[r] /\ S \subseteq LiveIds(r)
      apply == a="allow" /\ det[r] /\ S \subseteq LiveIds(r)
      marked == {IF f.id \in S THEN [f EXCEPT !.archived=v, !.touched=TRUE, !.touchedAt=clock] ELSE f : f \in fs[r]}
  IN /\ Step(r,ok,det,rule,IF apply THEN [fs EXCEPT ![r]=marked] ELSE fs,mem) /\ UNCHANGED <<clock,nextId>>

AddMember(r,m,a) ==
  LET ok == a="allow" /\ det[r] /\ m # "self" /\ m \notin mem[r] /\ Cardinality(mem[r]) < MemberCap
      apply == a="allow" /\ det[r] /\ m # "self" /\ m \notin mem[r] /\ Cardinality(mem[r]) < MemberCap
  IN /\ Step(r,ok,det,rule,fs,IF apply THEN [mem EXCEPT ![r]=mem[r] \cup {m}] ELSE mem) /\ UNCHANGED <<clock,nextId>>

DeleteMember(r,m,a) ==
  LET ok == a="allow" /\ det[r] /\ m \in mem[r]
      apply == a="allow" /\ det[r] /\ m \in mem[r]
  IN /\ Step(r,ok,det,rule,fs,IF apply THEN [mem EXCEPT ![r]=mem[r] \ {m}] ELSE mem) /\ UNCHANGED <<clock,nextId>>

Tick == /\ phase="ready" /\ clock < MaxClock /\ clock'=clock+1
        /\ UNCHANGED <<phase,det,rule,fs,mem,nextId,prior,permit,target>>
Reopen == /\ phase="finished" /\ phase'="ready" /\ UNCHANGED <<det,rule,fs,mem,clock,nextId,prior,permit,target>>

Next == \/ \E r \in {"r1"}, a \in Auth :
             \/ CreateDetector(r,a) \/ DeleteDetector(r,a)
             \/ \E k \in Rules : SetRule(r,k,a)
             \/ \E t \in Types : Sample(r,t,a)
             \/ \E S \in SUBSET Ids, v \in BOOLEAN : S # {} /\ Mark(r,S,v,a)
             \/ \E m \in Accounts : AddMember(r,m,a) \/ DeleteMember(r,m,a)
        \/ Tick \/ Reopen

Finding == [id : Ids \cup {9}, type : Types, born : 0..MaxClock, archived : BOOLEAN, birthRule : BOOLEAN, touched : BOOLEAN, touchedAt : 0..MaxClock]
TypeOK == /\ phase \in {"ready","finished"} /\ permit \in BOOLEAN /\ target \in Regions
          /\ clock \in 0..MaxClock /\ nextId \in 1..3
          /\ \A r \in Regions : det[r] \in BOOLEAN /\ rule[r] \in Rules /\ fs[r] \subseteq Finding /\ mem[r] \subseteq Accounts
\* A refused request (denied, missing detector, invalid or over a limit) changes nothing.
RefusedFrame == (phase="finished" /\ ~permit) => State=prior
\* A request changes only the Region it was sent to.
RegionFrame == phase="finished" => \A r \in Regions : r # target =>
                 /\ det[r]=prior.det[r] /\ rule[r]=prior.rule[r] /\ fs[r]=prior.fs[r] /\ mem[r]=prior.mem[r]
\* Suppression archives a matching finding when it is created and never
\* changes a finding afterwards; only ArchiveFindings/UnarchiveFindings do.
SuppressionAtBirth == \A r \in Regions : \A f \in fs[r] :
                        ~f.touched => f.archived = (f.birthRule /\ f.type = "high")
\* At most Budget findings are retained per detector.
LiveBudget == \A r \in Regions : Cardinality(Live(r)) <= Budget
\* An expired finding is never changed by a later request.
ExpiredUntouched == \A r \in Regions : \A f \in fs[r] : f.touched => f.touchedAt < f.born + Ret
\* Deleting a detector deletes its filters, findings and members.
DetectorCascade == \A r \in Regions : ~det[r] => (fs[r] = {} /\ mem[r] = {} /\ rule[r] = "none")
\* The administrator account is never its own member, and the quota holds.
NoSelfMember == \A r \in Regions : "self" \notin mem[r]
MemberQuota == \A r \in Regions : Cardinality(mem[r]) <= MemberCap
=============================================================================
