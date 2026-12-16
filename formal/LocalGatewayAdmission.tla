----------------------- MODULE LocalGatewayAdmission -----------------------
\* One immutable route configuration and one subsequent private input frame.
\* Signature, audience, issuer and time verification are abstract inputs.
VARIABLES mode, frame, proof, bound, scoped, stage, emitted, projected, owned
policy == <<mode, frame, proof, bound, scoped>>
vars == <<policy, stage, emitted, projected, owned>>
Modes == {"public", "user", "client", "iam"}
Frames == {"request", "unmatched", "configuration"}
Proofs == {"absent", "user", "client", "iam"}

Init ==
  /\ mode \in Modes /\ frame \in Frames /\ proof \in Proofs
  /\ bound \in BOOLEAN /\ scoped \in BOOLEAN
  /\ stage = "ready" /\ emitted = FALSE /\ projected = FALSE /\ owned = TRUE

Admit ==
  /\ stage = "ready"
  /\ LET matches == frame = "request"
         valid == mode = "public" \/ (bound /\ proof = mode)
         grant == mode \notin {"user", "client"} \/ scoped
         accept == matches /\ valid /\ grant
     IN /\ emitted' = accept
        /\ projected' = (accept /\ mode \in {"user", "client"})
        /\ owned' = owned
  /\ stage' = "complete"
  /\ UNCHANGED policy

Next == Admit \/ (stage = "complete" /\ UNCHANGED vars)

TypeOK ==
  /\ mode \in Modes /\ frame \in Frames /\ proof \in Proofs
  /\ {bound, scoped, emitted, projected, owned} \subseteq BOOLEAN
  /\ stage \in {"ready", "complete"}

SealedConfiguration == owned
DeclaredRequest == emitted => frame = "request"
BoundProof == (emitted /\ mode # "public") => (bound /\ proof = mode)
RequiredGrant == (emitted /\ mode \in {"user", "client"}) => scoped
ProjectOnlyClaims == projected = (emitted /\ mode \in {"user", "client"})
ValidRequestDelivered ==
  (stage = "complete" /\ frame = "request" /\
   (mode = "public" \/ (bound /\ proof = mode /\ (mode = "iam" \/ scoped))))
  => emitted
=============================================================================
