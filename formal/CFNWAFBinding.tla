-------------------------- MODULE CFNWAFBinding --------------------------
EXTENDS TLC
Kinds == {"WebACL", "WebACLAssociation", "Unknown"}
TemplateAdmission == {"WebACL", "WebACLAssociation"}
ReportedKinds == {"WebACL", "WebACLAssociation"}
WAFAdvertisesCFN == TRUE
Stages == {"none", "home", "other"}
Origins == {"none", "stack", "native"}
Inputs == {"ok", "unsupported", "badLink", "denyStage", "denyACL", "cancel", "fault"}
VARIABLES stage, origin, receipt, stack, event, input, before
vars == <<stage, origin, receipt, stack, event, input, before>>
State == <<stage, origin, receipt, stack>>
Init == /\ stage \in Stages /\ origin = IF stage = "none" THEN "none" ELSE "native"
        /\ receipt = FALSE /\ stack = FALSE /\ event = "init" /\ input = "ok" /\ before = State

Admitted(i) == i = "ok"
Create(i) ==
    /\ ~stack /\ i \in Inputs /\ before' = State /\ input' = i
    /\ IF Admitted(i) /\ stage = "none"
          THEN /\ event' = "created" /\ stage' = "home" /\ origin' = "stack" /\ receipt' = TRUE /\ stack' = TRUE
          ELSE /\ event' = "refused" /\ UNCHANGED <<stage, origin, receipt, stack>>

Delete(i) ==
    /\ stack /\ i \in Inputs /\ before' = State /\ input' = i
    /\ IF Admitted(i) /\ (stage = "none" \/ (stage = "home" /\ receipt))
          THEN /\ event' = "deleted" /\ stage' = "none" /\ origin' = "none" /\ receipt' = FALSE /\ stack' = FALSE
          ELSE /\ event' = "refused" /\ UNCHANGED <<stage, origin, receipt, stack>>

NativeSet(target) ==
    /\ target \in {"home", "other"} /\ before' = State /\ input' = "ok" /\ stage' = target
    /\ IF target # stage
          THEN /\ event' = "replaced" /\ origin' = "native" /\ receipt' = FALSE
          ELSE /\ event' = "same" /\ UNCHANGED <<origin, receipt>>
    /\ UNCHANGED stack

NativeUnbind ==
    /\ before' = State /\ input' = "ok" /\ event' = "unbound" /\ stage' = "none" /\ origin' = "none"
    /\ receipt' = FALSE /\ UNCHANGED stack

ReadCapabilities ==
    /\ before' = State /\ input' = "ok" /\ event' = "capabilities"
    /\ UNCHANGED <<stage, origin, receipt, stack>>

Next == (\E i \in Inputs : Create(i) \/ Delete(i)) \/ (\E s \in Stages : NativeSet(s)) \/ NativeUnbind \/ ReadCapabilities
TypeOK == /\ stage \in Stages /\ origin \in Origins /\ receipt \in BOOLEAN /\ stack \in BOOLEAN
          /\ before \in (Stages \X Origins \X BOOLEAN \X BOOLEAN) /\ input \in Inputs
          /\ event \in {"init","created","deleted","refused","replaced","same","unbound","capabilities"}
CapabilitiesMatch == event = "capabilities" =>
                     WAFAdvertisesCFN /\ ReportedKinds = TemplateAdmission /\ "Unknown" \notin ReportedKinds
CreateRequiresEmptyStage == event = "created" => before[1] = "none"
AdmissionRequired == event \in {"created", "deleted"} => input = "ok"
CreateComplete == event = "created" => stage = "home" /\ origin = "stack" /\ receipt /\ stack
RefusalAtomic == event = "refused" => State = before
ChangedBindingLosesReceipt == event = "replaced" => ~receipt
RemovedBindingLosesReceipt == event = "unbound" => ~receipt
NativeRetryKeepsReceipt == event = "same" => receipt = before[3] /\ origin = before[2]
CleanupPreservesNative == event = "deleted" => before[2] # "native"
CleanupComplete == event = "deleted" => ~stack /\ ~receipt /\ stage = "none" /\ origin = "none"
===========================================================================
