---------------------- MODULE PCSTaggedCreateAdmission ----------------------
EXTENDS Naturals, FiniteSets
(* A single bounded admission with a captured policy, not IAM/SQL refinement.
   old/new denote distinct physical clusters; peer is already populated.
   The retired input is supplied, not a modeled Delete operation. *)
VARIABLE s
vars == <<s>>
Policies == SUBSET {"create", "tagOld", "tagNew"}
Inputs == {i \in [tagged: BOOLEAN, captured: Policies, later: Policies,
 receipt: {"none", "valid", "invalid"}, live: BOOLEAN,
 same: BOOLEAN, canceled: BOOLEAN, stored: BOOLEAN]:
 /\ (i.receipt="none" => ~i.live /\ i.same)
 /\ (i.receipt#"none" => ~i.canceled /\ i.stored)
 /\ (~i.tagged => i.receipt="none" /\ ~i.canceled /\ i.stored)}
InitialOwner(i) == IF i.live THEN {"old"} ELSE {}
InitialToken(i) == IF i.receipt="none" THEN "none" ELSE "old"
Target(i) == IF i.receipt="none" THEN "new" ELSE "old"
TagAllowed(i,p,target) == (IF target="old" THEN "tagOld" ELSE "tagNew") \in p
Primary(i) == "create" \in i.captured
Dependent(i) == ~i.tagged \/ TagAllowed(i,i.captured,Target(i))
Result(i) ==
 IF ~Primary(i) THEN "denied"
 ELSE IF i.receipt="invalid" THEN "unavailable"
 ELSE IF ~Dependent(i) THEN "denied"
 ELSE IF i.receipt#"none" /\ ~i.same THEN "conflict"
 ELSE IF i.receipt#"none" /\ ~i.live THEN "missing"
 ELSE IF i.receipt#"none" THEN "replay"
 ELSE IF i.canceled THEN "canceled"
 ELSE IF ~i.stored THEN "storageFailure"
 ELSE "created"
Init == \E i \in Inputs:
 s=[input |-> i,phase |-> "pending",result |-> "pending",
 owner |-> InitialOwner(i),token |-> InitialToken(i),peer |-> {"old"},
 usedPolicy |-> i.captured,usedTarget |-> Target(i)]
Run == /\ s.phase="pending"
 /\ LET i == s.input
        outcome == Result(i)
    IN s'=[s EXCEPT !.phase="done",!.result=outcome,
      !.owner=IF outcome="created" THEN InitialOwner(i) \cup {"new"} ELSE InitialOwner(i),
      !.token=IF outcome="created" THEN "new" ELSE InitialToken(i),
      !.usedPolicy=i.captured,!.usedTarget=Target(i),!.peer={"old"}]
Next == Run
Done == s.phase="done"
Acknowledged == s.result \in {"created","replay"}
TypeOK == /\ s.input \in Inputs /\ s.phase \in {"pending","done"}
 /\ s.result \in {"pending","denied","unavailable","conflict","missing","replay","canceled","storageFailure","created"}
 /\ s.owner \subseteq {"old","new"} /\ s.token \in {"none","old","new"}
 /\ s.peer \subseteq {"old","new"} /\ s.usedPolicy \in Policies
 /\ s.usedTarget \in {"old","new"}
SameSnapshot == Done => s.usedPolicy=s.input.captured
PhysicalTarget == Done => s.usedTarget=Target(s.input)
InvalidReceiptRefused == Done /\ Primary(s.input) /\ s.input.receipt="invalid" => s.result="unavailable"
PrimaryTagAuthority == Done /\ ( ~Primary(s.input) \/
 (s.input.receipt#"invalid" /\ ~Dependent(s.input))) => s.result="denied"
ConflictingReceiptRejected == Done /\ Primary(s.input) /\ Dependent(s.input) /\
 s.input.receipt="valid" /\ ~s.input.same => s.result="conflict"
NoResurrection == Done /\ s.input.receipt="valid" /\ ~s.input.live => ~Acknowledged /\ s.owner={}
RejectedFrame == Done /\ ~Acknowledged => s.owner=InitialOwner(s.input) /\ s.token=InitialToken(s.input)
ReplayUnchanged == Done /\ s.result="replay" => s.owner=InitialOwner(s.input) /\ s.token=InitialToken(s.input)
CanceledNoAck == Done /\ s.input.canceled => ~Acknowledged
StorageFailureNoAck == Done /\ ~s.input.stored => ~Acknowledged
PeerUnchanged == s.peer={"old"}
Spec == Init /\ [][Next]_vars
=============================================================================
