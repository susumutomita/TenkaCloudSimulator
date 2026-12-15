---------------------- MODULE AWSServiceRouting ----------------------
EXTENDS Naturals, Sequences
\* One signed operation, or the S3 read of an admitted local build.
\* The service authorization and wire checks are independent inputs.
VARIABLES target, sourceRead, verified, operatorKey, trusted, permitted,
          stage, attempts, worker, ran
vars == <<target, sourceRead, verified, operatorKey, trusted, permitted,
          stage, attempts, worker, ran>>
Backends == {"tenka", "emulator"}
WorkerOutcomes == {"off","zero","nonzero","foreign","timeout","stopped"}
Init ==
  /\ worker \in WorkerOutcomes
  /\ ran = FALSE
  /\ target \in Backends
  /\ sourceRead \in BOOLEAN
  /\ ~sourceRead => (worker = "off")
  /\ verified \in BOOLEAN
  /\ operatorKey \in BOOLEAN
  /\ trusted \in BOOLEAN
  /\ permitted \in BOOLEAN
  /\ stage = "new" /\ attempts = <<>>

Dispatch ==
  /\ stage = "new"
  /\ UNCHANGED <<worker,ran>>
  /\ LET accepted == verified
                     /\ (target = "tenka" \/ operatorKey)
                     /\ (~sourceRead \/ (trusted /\ permitted))
     IN /\ attempts' = IF accepted THEN <<target>> ELSE <<>>
        /\ stage' = IF accepted THEN "sent" ELSE "rejected"
  /\ UNCHANGED <<target, sourceRead, verified, operatorKey, trusted, permitted>>

Finish ==
  /\ stage = "sent"
  /\ stage' \in {"failed", "done"}
  /\ UNCHANGED worker
  /\ ran' = (worker # "off" /\ operatorKey)
  /\ (stage' = "done" /\ worker # "off") => (ran' /\ worker = "zero")
  /\ attempts' = attempts
  /\ UNCHANGED <<target, sourceRead, verified, operatorKey, trusted, permitted>>

Next == Dispatch \/ Finish \/ (stage \in {"rejected","failed","done"} /\ UNCHANGED vars)
TypeOK == /\ worker \in WorkerOutcomes /\ ran \in BOOLEAN
          /\ target \in Backends /\ attempts \in Seq(Backends)
          /\ stage \in {"new","rejected","sent","failed","done"}
          /\ {sourceRead,verified,operatorKey,trusted,permitted} \subseteq BOOLEAN
Authenticated == Len(attempts) > 0 => verified
OperatorDelegation == (target = "emulator" /\ Len(attempts) > 0) => operatorKey
AuthorizedSource == (sourceRead /\ Len(attempts) > 0) => (trusted /\ permitted)
SelectedOnce == stage \in {"sent","failed","done"} => attempts = <<target>>
WorkerAdmitted == ran => (sourceRead /\ operatorKey /\ verified /\ trusted /\ permitted)
OnlyWorkerSuccess == (stage = "done" /\ worker # "off") => (ran /\ worker = "zero")
======================================================================
