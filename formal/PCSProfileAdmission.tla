--------------------------- MODULE PCSProfileAdmission ---------------------------
EXTENDS Naturals, FiniteSets
(* Finite capture/read/decision witnesses, not Go/SQL/JSON/IAM refinement.
   No PCS wire mutation, scheduler readiness or allocation is modeled. *)
VARIABLE s
vars == <<s>>
Cases == {"allow","policyReplaced","freshPolicyDenied","missingPolicy","snapshotError",
 "deniedRole","conditionalDeny","wrongRole","wrongAccount","wrongServiceGrant",
 "retiredProfile","retiredRole","replacedProfile","replacedRole","emptyMembership",
 "wrongTrust","denyTrust","unrelatedTrustDeny","conditionalTrust","corruptProfile",
 "unsupportedRelevantKey","unsupportedUnrelatedKey","badOperator","requestServiceSpoof",
 "freshProfileLifetime","freshRoleLifetime","mixedBasePCS","serviceConditionOnPCS",
 "missingKnownTag","matchingTagDeny"}
Input(c) == [
 action |-> IF c \in {"mixedBasePCS","serviceConditionOnPCS"} THEN "pcs" ELSE "passRole",
 wireService |-> IF c="requestServiceSpoof" THEN "lambda" ELSE "ec2",
 policy |-> IF c \in {"missingPolicy","freshPolicyDenied"} THEN "deny" ELSE "allow",
 currentPolicy |-> IF c="policyReplaced" THEN "deny" ELSE IF c \in {"missingPolicy","freshPolicyDenied"} THEN "deny" ELSE "allow",
 snapshotOK |-> c # "snapshotError", parsed |-> c # "badOperator",
 permission |-> c \notin {"deniedRole","conditionalDeny","wrongRole","wrongAccount","wrongServiceGrant","serviceConditionOnPCS","matchingTagDeny"},
 profileLive |-> c # "retiredProfile", roleLive |-> c # "retiredRole",
 membership |-> c # "emptyMembership", profileValid |-> c # "corruptProfile",
 profileID |-> IF c \in {"replacedProfile","freshProfileLifetime"} THEN 2 ELSE 1,
 roleID |-> IF c \in {"replacedRole","freshRoleLifetime"} THEN 2 ELSE 1,
 expected |-> c \notin {"freshProfileLifetime","freshRoleLifetime"},
 trustAllow |-> c # "wrongTrust", trustDeny |-> c="denyTrust",
 trustConditional |-> c="conditionalTrust", unrelatedTrustDeny |-> c="unrelatedTrustDeny",
 relevantSupported |-> c # "unsupportedRelevantKey",
 unrelatedSupported |-> c # "unsupportedUnrelatedKey"]
Current(i) == i.profileLive /\ i.roleLive /\ i.membership /\ i.profileValid /\
 (~i.expected \/ (i.profileID=1 /\ i.roleID=1))
Trust(i) == i.trustAllow /\ ~i.trustDeny /\ ~i.trustConditional
GoodReferences(i) == Current(i) /\ Trust(i)
Expected(i) == i.snapshotOK /\ i.parsed /\ i.policy="allow" /\ i.permission /\
 GoodReferences(i) /\ i.relevantSupported
Init == \E c \in Cases:
 s=[case |-> c,input |-> Input(c),phase |-> "capture",captured |-> "none",
 referenceOK |-> FALSE,usedService |-> "none",usedRole |-> "none",accepted |-> FALSE,
 owner |-> "initial",peer |-> "populated-peer"]
Capture == /\ s.phase="capture"
 /\ s'=[s EXCEPT !.captured=IF s.input.snapshotOK THEN s.input.policy ELSE "error",
 !.phase=IF s.input.snapshotOK /\ s.input.parsed THEN "transaction" ELSE "done"]
Transaction == /\ s.phase="transaction"
 /\ s'=[s EXCEPT !.referenceOK=GoodReferences(s.input),
 !.phase=IF GoodReferences(s.input) THEN "decision" ELSE "done"]
Decide == /\ s.phase="decision"
 /\ s'=[s EXCEPT !.usedService=IF s.input.action="passRole" THEN "ec2" ELSE "none",
 !.usedRole="actual-role",
 !.accepted=s.captured="allow" /\ s.input.permission /\ s.input.relevantSupported,
 !.phase="done"]
Next == Capture \/ Transaction \/ Decide
TypeOK == /\ s.case \in Cases /\ s.input=Input(s.case)
 /\ s.phase \in {"capture","transaction","decision","done"}
 /\ s.captured \in {"none","allow","deny","error"}
 /\ s.referenceOK \in BOOLEAN /\ s.accepted \in BOOLEAN
 /\ s.usedService \in {"none","ec2","lambda"}
 /\ s.usedRole \in {"none","actual-role","other-role"}
 /\ s.owner \in {"initial","changed"} /\ s.peer \in {"populated-peer","changed"}
CapturedPolicy == s.phase="done" => s.accepted=Expected(s.input)
CurrentIncarnations == s.referenceOK => s.input.profileLive /\ s.input.roleLive /\
 s.input.membership /\ s.input.profileValid /\ (~s.input.expected \/ (s.input.profileID=1 /\ s.input.roleID=1))
TrustBoundary == s.referenceOK => s.input.trustAllow /\ ~s.input.trustDeny /\ ~s.input.trustConditional
ExactRole == s.usedRole # "none" => s.usedRole="actual-role"
ProviderServiceOnly == s.usedRole # "none" =>
 s.usedService=(IF s.input.action="passRole" THEN "ec2" ELSE "none")
ContextCoverage == s.accepted => s.input.relevantSupported
SnapshotAuthority == s.accepted => s.input.snapshotOK /\ s.input.parsed /\ s.captured="allow"
RoleAuthority == s.accepted => s.input.permission
OwnerFrame == s.owner="initial"
PeerFrame == s.peer="populated-peer"
PositiveWitness == (s.phase="done" /\ s.case \in {"allow","policyReplaced","unrelatedTrustDeny","unsupportedUnrelatedKey","requestServiceSpoof","freshProfileLifetime","freshRoleLifetime","mixedBasePCS","missingKnownTag"}) => s.accepted
Spec == Init /\ [][Next]_vars
==================================================================================
