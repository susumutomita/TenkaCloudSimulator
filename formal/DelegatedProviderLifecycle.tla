------------------- MODULE DelegatedProviderLifecycle -------------------
EXTENDS Naturals
\* One dispatched resource, one provider response and one provisioning walk.
\* A verified early reply waits until the walk reaches the barrier.
VARIABLES published, barrier, reply, delivered, selection, mounted, limit, elapsed, running
Choices == {"pinned", "unknown", "otherVersion"}
Ticks == 0..3
Init ==
    /\ published = FALSE /\ barrier = FALSE /\ reply = "empty" /\ delivered = 0
    /\ selection \in Choices /\ mounted = FALSE
    /\ limit \in 1..2 /\ elapsed = 0 /\ running = FALSE

Dispatch ==
    /\ published = FALSE /\ selection = "pinned"
    /\ mounted' = TRUE /\ published' = TRUE /\ running' = TRUE
    /\ UNCHANGED <<selection, barrier, reply, delivered, limit, elapsed>>

Respond ==
    /\ published /\ reply = "empty"
    /\ \E input \in {"verified", "wrongRequest", "badSignature"} :
          reply' = IF input = "verified" THEN input ELSE reply
    /\ UNCHANGED <<published, barrier, delivered, selection, mounted, limit, elapsed, running>>

Wait ==
    /\ published /\ barrier' = TRUE
    /\ UNCHANGED <<published, reply, delivered, selection, mounted, limit, elapsed, running>>

Deliver ==
    /\ barrier /\ reply = "verified" /\ delivered = 0
    /\ delivered' = delivered + 1
    /\ UNCHANGED <<published, barrier, reply, selection, mounted, limit, elapsed, running>>

Tick ==
    /\ running /\ elapsed < 3
    /\ elapsed' = elapsed + 1
    /\ running' = (elapsed' < limit)
    /\ UNCHANGED <<published, barrier, reply, delivered, selection, mounted, limit>>

Next == Dispatch \/ Respond \/ Wait \/ Deliver \/ Tick \/ UNCHANGED
    <<published, barrier, reply, delivered, selection, mounted, limit, elapsed, running>>
TypeOK ==
    /\ {published, barrier, mounted, running} \subseteq BOOLEAN
    /\ reply \in {"empty", "verified", "wrongRequest", "badSignature"}
    /\ selection \in Choices /\ elapsed \in Ticks /\ limit \in 1..2 /\ delivered \in 0..2
ExactLayer == mounted => selection = "pinned"
VerifiedReply == reply # "empty" => (published /\ reply = "verified")
SingleDelivery == delivered > 0 => (delivered = 1 /\ barrier /\ reply = "verified")
FunctionDeadline == running => elapsed < limit
=========================================================================
