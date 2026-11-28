----------------------- MODULE PCSClusterRetirement -----------------------
EXTENDS Naturals, FiniteSets
(* Seeded single-admission classifier, not SQL/Go/protocol/clock refinement.
   A retired old identity and a same-name new identity are supplied inputs,
   not modeled Delete->Create, disk restart or delivery transitions. *)
VARIABLE s
vars == <<s>>
Cases == {"fresh", "tokenless", "replay", "nearExpiry", "expired",
 "foreign", "missingReceipt", "invalidScope", "unreadableReceipt",
 "badFingerprint", "restoredOld", "changedSelector", "queue", "group",
 "cancelDelete", "deadlineReceipt", "storageDelete", "storageReceipt",
 "unobservedCommit", "freshAtCap", "replayAtCap", "snapshotFailure"}
Policies == SUBSET {"old", "new"}
LiveCases == {"replay", "nearExpiry", "invalidScope", "unreadableReceipt",
 "badFingerprint", "restoredOld", "changedSelector", "replayAtCap"}
NewCases == (LiveCases \ {"restoredOld"}) \cup {"expired", "foreign", "missingReceipt"}
Input(c,p,l) == [case |-> c, captured |-> p, later |-> l,
 receipt |-> IF c \in LiveCases THEN "live" ELSE IF c="expired" THEN "expired"
 ELSE IF c="foreign" THEN "foreign" ELSE "none",
 oldPresent |-> c \notin NewCases, newPresent |-> c \in NewCases,
 hasToken |-> c#"tokenless", captureOK |-> c#"snapshotFailure",
 refOK |-> c \notin {"invalidScope", "unreadableReceipt"},
 hashOK |-> c#"badFingerprint", same |-> c#"changedSelector",
 child |-> IF c="queue" THEN "queue" ELSE IF c="group" THEN "group" ELSE "none",
 capacity |-> c \notin {"freshAtCap", "replayAtCap"},
 cancel |-> c \in {"cancelDelete", "deadlineReceipt"},
 storageOK |-> c \notin {"storageDelete", "storageReceipt"},
 unobserved |-> c="unobservedCommit"]
InitialOwner(i) == {"sibling"} \cup (IF i.oldPresent THEN {"old"} ELSE {})
 \cup (IF i.newPresent THEN {"new"} ELSE {})
InitialReceipt(i) == IF i.receipt="live" THEN "old"
 ELSE IF i.receipt="expired" THEN "expired-old" ELSE "none"
InitialForeign(i) == IF i.receipt="foreign" THEN "old" ELSE "none"
FreshTarget(i) == IF i.newPresent THEN "new" ELSE "old"
Retained(i) == i.receipt="live"
ActualTarget(i) == IF Retained(i) THEN "old" ELSE FreshTarget(i)
ActualPolicy(i) == i.captured
Allowed(i,target) == target \in ActualPolicy(i)
RefOK(i) == i.refOK
HashOK(i) == i.hashOK
FreshOutcome(i) == IF i.child#"none" THEN "children"
 ELSE IF ~i.capacity THEN "quota"
 ELSE IF i.cancel THEN "interrupted"
 ELSE IF ~i.storageOK THEN "storageFailure"
 ELSE IF i.unobserved THEN "unknown" ELSE "deleted"
Result(i) == IF ~i.captureOK THEN "unavailable"
 ELSE IF Retained(i) /\ ~RefOK(i) THEN "unavailable"
 ELSE IF ~Allowed(i,ActualTarget(i)) THEN "denied"
 ELSE IF Retained(i) /\ ~HashOK(i) THEN "unavailable"
 ELSE IF Retained(i) /\ ~i.same THEN "conflict"
 ELSE IF Retained(i) /\ ActualTarget(i) \in InitialOwner(i) THEN "unavailable"
 ELSE IF Retained(i) THEN "replayed" ELSE FreshOutcome(i)
WillCommit(i) == Result(i) \in {"deleted", "unknown"}
Init == \E c \in Cases, p \in Policies, l \in Policies:
 LET i == Input(c,p,l) IN
 s=[input |-> i,phase |-> "pending",result |-> "pending",committed |-> FALSE,
 owner |-> InitialOwner(i),receipt |-> InitialReceipt(i),foreign |-> InitialForeign(i),
 expiredOther |-> TRUE,sequence |-> 7,peer |-> "populated-peer",
 usedRetained |-> FALSE,usedTarget |-> "none",usedPolicy |-> {}]
Run == /\ s.phase="pending"
 /\ LET i == s.input IN
 s'=[s EXCEPT !.phase="done",!.result=Result(i),!.committed=WillCommit(i),
 !.usedRetained=IF i.captureOK THEN Retained(i) ELSE FALSE,
 !.usedTarget=IF i.captureOK /\ (~Retained(i) \/ RefOK(i)) THEN ActualTarget(i) ELSE "none",
 !.usedPolicy=IF i.captureOK THEN ActualPolicy(i) ELSE {},
 !.owner=IF WillCommit(i) THEN InitialOwner(i) \ {ActualTarget(i)} ELSE InitialOwner(i),
 !.receipt=IF WillCommit(i) /\ i.hasToken THEN ActualTarget(i) ELSE InitialReceipt(i),
 !.foreign=InitialForeign(i),
 !.expiredOther=IF WillCommit(i) /\ i.hasToken THEN FALSE ELSE TRUE,
 !.sequence=7,!.peer="populated-peer"]
Done == s.phase="done"
Frame == /\ s.owner=InitialOwner(s.input) /\ s.receipt=InitialReceipt(s.input)
 /\ s.foreign=InitialForeign(s.input) /\ s.expiredOther /\ s.sequence=7
ExpectedTarget(i) == IF i.receipt="live" THEN "old" ELSE FreshTarget(i)
ExpectedGrant(i) == ExpectedTarget(i) \in i.captured
EligibleLive(i) == i.captureOK /\ i.receipt="live" /\ i.refOK /\ i.hashOK
 /\ "old" \in i.captured
FreshEligible(i) == i.captureOK /\ i.receipt#"live" /\ ExpectedGrant(i)
 /\ i.child="none" /\ i.capacity /\ ~i.cancel /\ i.storageOK
TypeOK == /\ s.input \in {Input(c,p,l): c \in Cases,p \in Policies,l \in Policies}
 /\ s.phase \in {"pending","done"} /\ s.committed \in BOOLEAN
 /\ s.owner \subseteq {"old","new","sibling"}
 /\ s.receipt \in {"none","old","new","expired-old"}
 /\ s.foreign \in {"none","old"} /\ s.expiredOther \in BOOLEAN
 /\ s.usedRetained \in BOOLEAN /\ s.usedTarget \in {"none","old","new"}
 /\ s.usedPolicy \in Policies /\ s.sequence \in Nat
 /\ s.peer \in {"populated-peer","changed-peer"}
 /\ s.result \in {"pending","deleted","unknown","replayed","denied","conflict",
 "unavailable","quota","children","interrupted","storageFailure"}
PhysicalTarget == Done /\ s.input.captureOK =>
 /\ s.usedRetained=(s.input.receipt="live")
 /\ (s.input.refOK => s.usedTarget=ExpectedTarget(s.input))
CapturedPolicy == Done => s.usedPolicy=(IF s.input.captureOK THEN s.input.captured ELSE {})
ActorBoundary == Done /\ s.input.captureOK /\
 (s.input.receipt#"live" \/ s.input.refOK) /\ ~ExpectedGrant(s.input) => s.result="denied"
MalformedBoundary == Done /\ s.input.captureOK /\ s.input.receipt="live" /\
 (~s.input.refOK \/ ("old" \in s.input.captured /\ ~s.input.hashOK)) => s.result="unavailable"
RequestIdentity == Done /\ EligibleLive(s.input) /\ ~s.input.same => s.result="conflict" /\ Frame
ReceiptConsistency == Done /\ EligibleLive(s.input) /\ s.input.same /\ s.input.oldPresent => s.result="unavailable" /\ Frame
RetainedReplay == Done /\ EligibleLive(s.input) /\ s.input.same /\ ~s.input.oldPresent => s.result="replayed" /\ Frame
ChildProtection == Done /\ s.input.child#"none" => ~s.committed
CanceledFrame == Done /\ s.input.cancel => ~s.committed /\ Frame
StorageFrame == Done /\ ~s.input.storageOK => ~s.committed /\ Frame
FailureFrame == Done /\ ~s.committed => Frame
LiveSibling == "sibling" \in s.owner
LiveForeignReceipt == s.foreign=InitialForeign(s.input)
PeerFrame == s.peer="populated-peer"
AtomicRetirement == Done /\ s.committed =>
 /\ ExpectedTarget(s.input) \notin s.owner
 /\ s.sequence=7
 /\ (IF s.input.hasToken THEN s.receipt=ExpectedTarget(s.input) /\ ~s.expiredOther
     ELSE s.receipt=InitialReceipt(s.input) /\ s.expiredOther)
FreshSuccess == Done /\ FreshEligible(s.input) => s.committed /\ s.result \in {"deleted","unknown"}
NoFalseACK == Done /\ s.result \in {"deleted","replayed"} =>
 /\ ExpectedGrant(s.input) /\ ExpectedTarget(s.input) \notin s.owner
Spec == Init /\ [][Run]_vars
=============================================================================
