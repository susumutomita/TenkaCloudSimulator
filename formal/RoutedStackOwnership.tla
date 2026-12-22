---------------------- MODULE RoutedStackOwnership ----------------------
EXTENDS TLC

\* One inline CREATE and a second generation with recycled display names.
\* The router compares backend-assigned identities, not display names.
None == "none"
Local == [stack |-> "stack-a", change |-> "change-a"]
EmptyPair == [stack |-> None, change |-> None]
Stacks == {"stack-a", "stack-b"}
Pairs == [stack : Stacks, change : {"change-a", "change-b"}]

Checks == [stack : Stacks, resource : Stacks, ready : BOOLEAN, complete : BOOLEAN]
EmptyCheck == [stack |-> None, resource |-> None, ready |-> FALSE, complete |-> FALSE]
Expected == [stack |-> Local.stack, resource |-> Local.stack, ready |-> TRUE, complete |-> TRUE]
Policies == {"valid", "bad-version", "reserved-name", "bad-destination", "bad-output"}

\* "same" means an identical, pre-existing configuration without a create
\* receipt. "other" is a conflicting owner, including replacement after Put.
Existing == {None, "same", "other"}
Logs == Existing \cup {"ours"}
Facets == {"edge-acl", "logging", "outputs", "stack-resources"}
Phases == {"idle", "pending", "executing", "bound", "prepared", "written",
           "verified", "live", "cleanup", "cancelled", "deleted"}
VARIABLE s

Init ==
    \E prior \in Existing :
      s = [phase |-> "idle", plan |-> EmptyPair, executed |-> EmptyPair,
           check |-> EmptyCheck, policy |-> None, prior |-> prior,
           log |-> prior, wrote |-> FALSE, observed |-> None, owned |-> FALSE,
           visible |-> {}, deleting |-> None, removed |-> None, deleted |-> None]

Create(pair) ==
    /\ s.phase = "idle"
    /\ pair = Local
    /\ s' = [s EXCEPT !.phase = "pending", !.plan = pair]

Execute(request) ==
    /\ s.phase = "pending"
    /\ request = s.plan
    /\ s' = [s EXCEPT !.phase = "executing", !.executed = request]

Cancel(change) ==
    /\ s.phase = "pending"
    /\ change = s.plan.change
    /\ s' = [s EXCEPT !.phase = "cancelled"]

\* An unsuccessful readiness, binding or provider check rolls back this
\* CREATE by its stored stack ID. Pending backend reads may stutter.
Rollback ==
    [s EXCEPT !.phase = "cleanup", !.deleting = s.plan.stack, !.visible = {}]

Confirm(reply) ==
    /\ s.phase = "executing"
    /\ IF reply.stack = s.plan.stack /\ reply.resource = s.plan.stack /\ reply.ready /\ reply.complete
       THEN s' = [s EXCEPT !.phase = "bound", !.check = reply]
       ELSE s' = Rollback

Validate(policy) ==
    /\ s.phase = "bound"
    /\ IF policy = "valid"
       THEN s' = [s EXCEPT !.phase = "prepared", !.policy = policy]
       ELSE s' = Rollback

\* A successful Put alone confers no authority to publish or remove a log.
Put ==
    /\ s.phase = "prepared"
    /\ IF s.log = None
       THEN s' = [s EXCEPT !.phase = "written", !.log = "ours", !.wrote = TRUE]
       ELSE s' = Rollback

Verify ==
    /\ s.phase = "written"
    /\ IF s.log = "ours"
       THEN s' = [s EXCEPT !.phase = "verified", !.observed = s.log, !.owned = TRUE]
       ELSE s' = Rollback

\* A failed later provider also requires reversing any recorded ownership.
Abort ==
    /\ s.phase \in {"executing", "prepared", "verified"}
    /\ s' = Rollback

Commit ==
    /\ s.phase = "verified"
    /\ s' = [s EXCEPT !.phase = "live", !.visible = Facets]

\* External replacement can intervene before read-back or at cleanup.
\* A prior verification receipt is not evidence of the current owner.
Drift(replacement) ==
    /\ s.phase \in {"written", "live", "cleanup"}
    /\ s.log = "ours"
    /\ s' = [s EXCEPT !.log = replacement]

\* A caller can also delete the stack while the backend still creates its part.
BeginDelete(target) ==
    /\ s.phase \in {"pending", "executing", "live"}
    /\ target = s.plan.stack
    /\ s' = [s EXCEPT !.phase = "cleanup", !.visible = {}, !.deleting = target]

\* Conflict or ambiguous read-back leaves the cleanup fence in place.
\* A confirmed absence can retire a receipt without deleting anything.
ReleaseLog ==
    /\ s.phase = "cleanup" /\ s.owned
    /\ s.log \in {None, "ours"}
    /\ s' = [s EXCEPT !.removed = s.log, !.log = None, !.owned = FALSE]

DeleteStack ==
    /\ s.phase = "cleanup"
    /\ ~s.owned
    /\ s' = [s EXCEPT !.phase = "deleted", !.deleted = s.deleting]

Next ==
    \/ \E pair \in Pairs : Create(pair) \/ Execute(pair) \/ Cancel(pair.change)
    \/ \E reply \in Checks : Confirm(reply)
    \/ \E policy \in Policies : Validate(policy)
    \/ Put \/ Verify \/ Commit \/ Abort
    \/ \E replacement \in {None, "other"} : Drift(replacement)
    \/ \E target \in Stacks : BeginDelete(target)
    \/ ReleaseLog \/ DeleteStack
    \/ UNCHANGED s

TypeOK ==
    s \in [phase : Phases, plan : Pairs \cup {EmptyPair}, executed : Pairs \cup {EmptyPair},
           check : Checks \cup {EmptyCheck}, policy : Policies \cup {None},
           prior : Existing, log : Logs, wrote : BOOLEAN, observed : Logs, owned : BOOLEAN,
           visible : SUBSET Facets, deleting : Stacks \cup {None}, removed : Logs,
           deleted : Stacks \cup {None}]

BoundChangeIdentity ==
    /\ s.plan \in {EmptyPair, Local}
    /\ (s.executed # EmptyPair => s.executed = Local /\ s.executed = s.plan)

ReadyPhysicalBindings ==
    (s.phase \in {"bound", "prepared", "written", "verified", "live"} \/ s.wrote)
       => s.check = Expected /\ s.executed = Local

PrevalidatedPolicy ==
    (s.phase \in {"prepared", "written", "verified", "live"} \/ s.wrote)
       => s.policy = "valid"

NoCrossAdoption ==
    s.prior # None => ~s.wrote /\ ~s.owned /\ s.log = s.prior

VerifiedLoggingOwner ==
    /\ (s.owned => s.wrote /\ s.observed = "ours")
    /\ (s.phase \in {"verified", "live"} => s.owned)

AtomicPublication ==
    s.visible = (IF s.phase = "live" THEN Facets ELSE {})

SnapshotMember(id, unique, ready) ==
    IF s.phase = "live" /\ id = s.plan.stack /\ unique /\ ready
    THEN s.visible ELSE {}

SnapshotOwnership ==
    \A id \in Stacks, unique \in BOOLEAN, ready \in BOOLEAN :
        SnapshotMember(id, unique, ready) =
            (IF id = Local.stack /\ unique /\ ready THEN s.visible ELSE {})

OwnLogRemoval ==
    s.removed # None => s.removed = "ours" /\ s.observed = "ours" /\ s.wrote

FencedStackDeletion ==
    /\ (s.deleting # None => s.deleting = Local.stack /\ s.plan = Local)
    /\ (s.phase = "deleted" => s.deleted = Local.stack /\ ~s.owned)
=========================================================================
