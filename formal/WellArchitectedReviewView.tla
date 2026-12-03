------------------------ MODULE WellArchitectedReviewView ------------------------
EXTENDS Naturals
\* The component is keyed by the current workload and region. It publishes
\* only the active read and disables writes when a milestone is selected.
VARIABLES scope, pending, displayed, receipt, delivered, before, attempted, sent, accepted, didSucceed, ownsRequest
vars == <<scope,pending,displayed,receipt,delivered,before,attempted,sent,accepted,didSucceed,ownsRequest>>
Init == /\ scope="live" /\ pending="none" /\ displayed="none" /\ receipt="none"
        /\ delivered="none" /\ before="none" /\ attempted=FALSE /\ sent=FALSE /\ accepted=FALSE /\ didSucceed=FALSE /\ ownsRequest=FALSE
Select(v) == /\ scope'=v /\ pending'=v /\ displayed'="none" /\ accepted'=FALSE
             /\ attempted'=FALSE /\ UNCHANGED <<receipt,delivered,before,sent,didSucceed,ownsRequest>>
Submit == /\ attempted'=TRUE /\ before'=scope /\ sent'=(scope="live" /\ pending="none")
          /\ receipt'=(IF sent' THEN "live" ELSE receipt)
          /\ accepted'=FALSE
          /\ UNCHANGED <<scope,pending,displayed,delivered,didSucceed,ownsRequest>>
Deliver(v,ok,owns) == /\ didSucceed'=ok /\ ownsRequest'=owns /\ delivered'=v /\ before'=scope /\ attempted'=FALSE
                 /\ accepted'=(ok /\ owns /\ v=scope /\ pending=v)
                 /\ displayed'=(IF accepted' THEN v ELSE displayed)
                 /\ pending'=(IF owns /\ v=pending THEN "none" ELSE pending)
                 /\ UNCHANGED <<scope,receipt,sent>>
Next == \/ \E v \in {"live","saved"}: Select(v)
        \/ Submit
        \/ \E v \in {"live","saved"}, ok \in BOOLEAN, owns \in BOOLEAN: Deliver(v,ok,owns)
TypeOK == /\ scope \in {"live","saved"} /\ pending \in {"live","saved","none"}
          /\ displayed \in {"live","saved","none"} /\ receipt \in {"live","none"} /\ sent \in BOOLEAN
MatchingView == displayed="none" \/ displayed=scope
ImmutableSelection == attempted /\ before="saved" => ~sent
CurrentReply == accepted => delivered=before
SuccessfulRead == accepted => didSucceed
ActiveRequest == accepted => ownsRequest
Readback == accepted => displayed=delivered
NativeWrite == attempted /\ before="live" /\ pending="none" => sent /\ receipt="live"
====
