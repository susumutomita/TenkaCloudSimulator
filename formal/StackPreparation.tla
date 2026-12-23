---------------------- MODULE StackPreparation ----------------------
EXTENDS Naturals
\* One stack request that the AWS Emulator owns, then one custom resource
\* message from its CloudFormation. "gap" is content the emulator lacks.
VARIABLES caller, template, queue, phase, verified, reader, copied, stack, signer,
          readback, message, applied, answer, acknowledged
request == <<caller, template, queue>>
channel == <<message, applied, answer, acknowledged>>
vars == <<request, phase, verified, reader, copied, stack, signer, readback, channel>>

Callers == [identity : {"operator", "role"}, signature : {"valid", "forged"}, mayRead : BOOLEAN]
Templates == [stored : BOOLEAN, gap : {"none", "supplied", "missing"}, pool : BOOLEAN]
\* "delete" ends a resource without work. "remove" ends one whose files go too.
Messages == [kind : {"apply", "delete", "remove"}, host : {"pinned", "other"}, own : BOOLEAN]

Init ==
  /\ caller \in Callers /\ template \in Templates /\ message \in Messages
  /\ queue \in {"serving", "broken"}
  /\ phase = "received" /\ verified = FALSE /\ reader = "none" /\ copied = FALSE
  /\ stack = "none" /\ signer = "none" /\ readback = "none"
  /\ applied = "no" /\ answer = "none" /\ acknowledged = FALSE

SignatureAccepted == caller.signature = "valid"
Verify ==
  /\ phase = "received"
  /\ phase' = IF SignatureAccepted THEN "verified" ELSE "refused"
  /\ verified' = SignatureAccepted
  /\ UNCHANGED <<request, reader, copied, stack, signer, readback, channel>>

ReadAs == caller.identity
ReadAllowed == ~template.stored \/ ReadAs = "operator" \/ caller.mayRead
Read ==
  /\ phase = "verified"
  /\ phase' = IF ReadAllowed THEN "read" ELSE "refused"
  /\ reader' = IF ReadAllowed THEN ReadAs ELSE "none"
  /\ UNCHANGED <<request, verified, copied, stack, signer, readback, channel>>

Suppliable == template.gap # "missing"
Changes == template.gap = "supplied" \/ template.pool
Prepare ==
  /\ phase = "read"
  /\ phase' = IF Suppliable THEN "prepared" ELSE "refused"
  /\ copied' = (Suppliable /\ template.gap = "supplied")
  /\ UNCHANGED <<request, verified, reader, stack, signer, readback, channel>>

\* A stack whose custom resources nobody would answer hangs, so the queue that
\* brings their messages must serve before the emulator gets the request.
MessagesArrive == ~template.pool \/ queue = "serving"
Expect ==
  /\ phase = "prepared" /\ ~MessagesArrive
  /\ phase' = "refused"
  /\ UNCHANGED <<request, verified, reader, copied, stack, signer, readback, channel>>

Send ==
  /\ phase = "prepared" /\ MessagesArrive
  /\ phase' = "sent"
  /\ stack' = IF Changes THEN "prepared" ELSE "original"
  /\ signer' = caller.identity
  /\ UNCHANGED <<request, verified, reader, copied, readback, channel>>

ReadBack ==
  /\ phase = "sent" /\ readback = "none"
  /\ readback' = "original"
  /\ UNCHANGED <<request, phase, verified, reader, copied, stack, signer, channel>>

\* The pool or the bucket must belong to the stack that sent the message. The
\* change is confirmed before the answer. Either call can fail.
PoolOwned == message.own
Apply ==
  /\ phase = "sent" /\ template.pool /\ message.host = "pinned"
  /\ message.kind # "delete" /\ applied = "no"
  /\ applied' \in IF PoolOwned THEN {"confirmed", "failed"} ELSE {"failed"}
  /\ UNCHANGED <<request, phase, verified, reader, copied, stack, signer, readback, message, answer, acknowledged>>

Destination == message.host = "pinned"
Verdict == IF message.kind = "delete" \/ applied = "confirmed" THEN "success" ELSE "failed"
Ready == message.kind = "delete" \/ applied # "no"
Answer ==
  /\ phase = "sent" /\ template.pool /\ answer = "none" /\ Destination /\ Ready
  /\ answer' = Verdict
  /\ UNCHANGED <<request, phase, verified, reader, copied, stack, signer, readback, message, applied, acknowledged>>

Finished == answer # "none" \/ message.host # "pinned"
Acknowledge ==
  /\ phase = "sent" /\ template.pool /\ ~acknowledged /\ Finished
  /\ acknowledged' = TRUE
  /\ UNCHANGED <<request, phase, verified, reader, copied, stack, signer, readback, message, applied, answer>>

Next == Verify \/ Read \/ Prepare \/ Expect \/ Send \/ ReadBack \/ Apply \/ Answer \/ Acknowledge
        \/ (phase \in {"refused", "sent"} /\ UNCHANGED vars)

TypeOK ==
  /\ caller \in Callers /\ template \in Templates /\ message \in Messages
  /\ queue \in {"serving", "broken"}
  /\ phase \in {"received", "verified", "read", "prepared", "sent", "refused"}
  /\ reader \in {"none", "operator", "role"} /\ signer \in {"none", "operator", "role"}
  /\ stack \in {"none", "original", "prepared"} /\ readback \in {"none", "original", "prepared"}
  /\ applied \in {"no", "confirmed", "failed"} /\ answer \in {"none", "success", "failed"}
  /\ {verified, copied, acknowledged} \subseteq BOOLEAN
VerifiedFirst == reader # "none" \/ copied \/ stack # "none" => verified /\ caller.signature = "valid"
CallerReads == reader # "none" => /\ reader = caller.identity
                                  /\ template.stored => caller.identity = "operator" \/ caller.mayRead
CallerSigns == stack # "none" => signer = caller.identity
MinimalChange == stack = "prepared" => template.gap # "none" \/ template.pool
NoGapSent == stack # "none" => template.gap # "missing" /\ (template.gap = "supplied" => copied)
ServedStack == stack # "none" /\ template.pool => queue = "serving"
OriginalReadback == readback # "none" => readback = "original"
PinnedAnswer == answer # "none" => message.host = "pinned"
HonestAnswer == answer = "success" /\ message.kind # "delete" => applied = "confirmed"
OwnPoolOnly == applied = "confirmed" => message.own
AnsweredBeforeAck == acknowledged /\ message.host = "pinned" => answer # "none"
======================================================================
