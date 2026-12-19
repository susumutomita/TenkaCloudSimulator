------------------------ MODULE SSMSecureString ------------------------
EXTENDS Naturals
\* One Standard SecureString in an authenticated standalone environment.
\* "sealed" represents a ciphertext bound to the selected record and version.
VARIABLES boot, phase, endpoint, version, stored, last
vars == <<boot, phase, endpoint, version, stored, last>>
Options == [existing: BOOLEAN, privateListener: BOOLEAN, keyMatches: BOOLEAN, sdk: BOOLEAN, filesReady: BOOLEAN]
Actions == {"overview", "hide", "show", "edit", "get", "decrypt"}
Requests == [op: Actions, ssm: BOOLEAN, kms: BOOLEAN, current: BOOLEAN]
Idle == [op |-> "hide", ssm |-> FALSE, kms |-> FALSE, current |-> FALSE]
Init ==
  /\ boot \in Options /\ phase = "init" /\ endpoint = FALSE
  /\ version = IF boot.existing THEN 1 ELSE 0
  /\ stored = IF version = 0 THEN "empty" ELSE "sealed"
  /\ last = [request |-> Idle, result |-> "mask"]
Start ==
  /\ phase = "init"
  /\ LET admitted == boot.privateListener /\ (version = 0 \/ boot.keyMatches)
                         /\ (~boot.sdk \/ boot.filesReady)
     IN /\ phase' = IF admitted THEN "live" ELSE "closed"
        /\ endpoint' = (admitted /\ boot.sdk)
  /\ UNCHANGED <<boot, version, stored, last>>
\* At most two committed versions. A denied write leaves the row alone.
Put(ssm,kms) ==
  /\ phase = "live" /\ version < 2
  /\ IF ssm /\ kms
     THEN /\ version' = version + 1 /\ stored' = "sealed"
     ELSE UNCHANGED <<version, stored>>
  /\ last' = [request |-> Idle, result |-> "mask"]
  /\ UNCHANGED <<boot, phase, endpoint>>
Read(q) ==
  /\ phase = "live" /\ version > 0
  /\ LET result == IF q.op \in {"overview","hide"} THEN "mask"
                   ELSE IF ~q.ssm THEN "denied"
                   ELSE IF q.op = "get" THEN stored
                   ELSE IF ~q.kms THEN "denied"
                   ELSE IF q.op \in {"show","edit"} /\ ~q.current THEN "stale"
                   ELSE "plain"
     IN last' = [request |-> q, result |-> result]
  /\ UNCHANGED <<boot, phase, endpoint, version, stored>>
Stop ==
  /\ phase = "live" /\ phase' = "closed" /\ endpoint' = FALSE
  /\ last' = [request |-> Idle, result |-> "mask"]
  /\ UNCHANGED <<boot, version, stored>>
Next == Start \/ Stop \/ (\E q \in Requests: Read(q))
        \/ (\E s,k \in BOOLEAN: Put(s,k)) \/ UNCHANGED vars
TypeOK ==
  /\ boot \in Options /\ phase \in {"init","live","closed"} /\ endpoint \in BOOLEAN
  /\ version \in 0..2 /\ stored \in {"empty","sealed","plain"}
  /\ last.request \in Requests /\ last.result \in {"mask","denied","sealed","plain","stale"}
PrivateStartup == phase = "live" => boot.privateListener
OriginalKey == (phase = "live" /\ boot.existing) => boot.keyMatches
PrivateEndpoint == endpoint => (phase = "live" /\ boot.sdk /\ boot.filesReady)
SealedStorage == (version > 0) => stored = "sealed"
MaskedOverview == last.request.op \in {"overview","hide"} => last.result = "mask"
DefaultRead == (last.request.op = "get" /\ last.request.ssm) => last.result = "sealed"
AuthorizedPlaintext ==
  last.result = "plain" => (last.request.ssm /\ last.request.kms /\
                             last.request.op \in {"decrypt","show","edit"})
CurrentSelection ==
  (last.request.op \in {"show","edit"} /\ last.result = "plain") => last.request.current
EditablePlaintext ==
  (last.request.op = "edit" /\ last.request.current /\ last.request.ssm /\ last.request.kms)
  => last.result = "plain"
========================================================================
