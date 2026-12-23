---------------------- MODULE RoutedStackOwnership ----------------------
EXTENDS Naturals, TLC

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
Phases == {"idle", "unproven", "pending", "executing", "bound", "prepared", "written",
           "verified", "live", "cleanup", "cancelled", "deleted"}
VARIABLE s

Init ==
    \E prior \in Existing :
      s = [phase |-> "idle", plan |-> EmptyPair, executed |-> EmptyPair,
           check |-> EmptyCheck, policy |-> None, prior |-> prior,
           made |-> FALSE, runs |-> 0, lost |-> FALSE, delivered |-> FALSE,
           log |-> prior, wrote |-> FALSE, observed |-> None, owned |-> FALSE,
           visible |-> {}, cause |-> None, deleting |-> None, removed |-> None, deleted |-> None]

\* A creation without an answer can have made the stack. Only an answer names its
\* identity, so until then nothing else is sent than the same creation again.
Create(pair) ==
    /\ s.phase \in {"idle", "unproven"}
    /\ pair = Local
    /\ \/ s' = [s EXCEPT !.phase = "pending", !.plan = pair, !.made = TRUE]
       \/ \E made \in {s.made, TRUE} : s' = [s EXCEPT !.phase = "unproven", !.made = made]

\* A refusal ends the plan only if no earlier creation can have made the stack.
NothingMade == ~s.made
Refuse ==
    /\ s.phase \in {"idle", "unproven"}
    /\ NothingMade
    /\ s' = [s EXCEPT !.phase = "cancelled"]

\* An execution without an answer can have begun. It is sent again only while the
\* backend still holds the stack for review.
InReview == s.runs = 0
Execute(request) ==
    /\ s.phase = "pending" \/ (s.phase = "executing" /\ s.lost /\ InReview)
    /\ request = s.plan
    /\ \/ s' = [s EXCEPT !.phase = "executing", !.executed = request, !.runs = @ + 1, !.lost = FALSE]
       \/ \E begun \in {0, 1} :
            s' = [s EXCEPT !.phase = "executing", !.executed = request, !.runs = @ + begun, !.lost = TRUE]

Cancel(change) ==
    /\ s.phase = "pending"
    /\ change = s.plan.change
    /\ s' = [s EXCEPT !.phase = "cancelled", !.made = FALSE]

\* A complete refusal of a readiness, binding or provider check rolls back this
\* CREATE by its stored stack ID. An answer that is missing or about another
\* stack does not: the next request for the stack repeats the check.
Rollback(cause) ==
    [s EXCEPT !.phase = "cleanup", !.deleting = s.plan.stack, !.visible = {}, !.cause = cause]
Unanswered ==
    [s EXCEPT !.phase = IF @ = "executing" THEN @ ELSE "prepared"]

\* A stack that is still in review has refused nothing.
Confirm(reply) ==
    /\ s.phase = "executing" /\ ~InReview
    /\ IF reply.stack = s.plan.stack /\ reply.resource = s.plan.stack /\ reply.ready /\ reply.complete
       THEN s' = [s EXCEPT !.phase = "bound", !.check = reply]
       ELSE s' = IF {reply.stack, reply.resource} = {s.plan.stack} THEN Rollback("refusal") ELSE Unanswered

Validate(policy) ==
    /\ s.phase = "bound"
    /\ IF policy = "valid"
       THEN s' = [s EXCEPT !.phase = "prepared", !.policy = policy]
       ELSE s' = Rollback("refusal")

\* A Put alone confers no authority to publish a log. One that got no answer can
\* have stored it, so every Put is a cleanup obligation from then on.
Vacant == s.log = None
Put ==
    /\ s.phase = "prepared"
    /\ Vacant
    /\ \/ s' = [s EXCEPT !.phase = "written", !.log = "ours", !.wrote = TRUE, !.owned = TRUE]
       \/ \E log \in {None, "ours"} :
            s' = [s EXCEPT !.log = log, !.wrote = TRUE, !.owned = TRUE]

\* Only a configuration that an earlier Put of this plan can have stored is
\* taken for its own. A pre-existing one is never adopted.
Resume ==
    /\ s.phase = "prepared"
    /\ ~Vacant
    /\ s' = IF s.wrote /\ s.log = "ours"
            THEN [s EXCEPT !.phase = "verified", !.observed = s.log]
            ELSE Rollback("refusal")

Verify ==
    /\ s.phase = "written"
    /\ IF s.log = "ours"
       THEN s' = [s EXCEPT !.phase = "verified", !.observed = s.log]
       ELSE s' = Rollback("refusal")

NoAnswer ==
    /\ s.phase \in {"executing", "prepared", "written"}
    /\ s' = Unanswered

\* A failed later provider also requires reversing any recorded ownership.
Abort ==
    /\ s.phase \in {"executing", "prepared", "verified"}
    /\ s' = Rollback("refusal")

Commit ==
    /\ s.phase = "verified"
    /\ s' = [s EXCEPT !.phase = "live", !.visible = Facets]

\* External replacement can intervene before read-back or at cleanup.
\* A prior verification receipt is not evidence of the current owner.
Drift(replacement) ==
    /\ s.phase \in {"prepared", "written", "live", "cleanup"}
    /\ s.log = "ours"
    /\ s' = [s EXCEPT !.log = replacement]

\* A caller can also delete the stack while the backend still creates its part,
\* or while an answer about the log is missing.
BeginDelete(target) ==
    /\ s.phase \in {"pending", "executing", "prepared", "live"}
    /\ target = s.plan.stack
    /\ s' = [s EXCEPT !.phase = "cleanup", !.visible = {}, !.cause = "deletion", !.deleting = target,
                     !.delivered = TRUE]

\* While the backend deletes a stack, its custom resources send requests. Before
\* they arrive for sure, neither part is touched. A caller's deletion is refused
\* until then. A rollback waits, and the stack stays hidden.
Deliver ==
    /\ s.phase = "cleanup" /\ ~s.delivered
    /\ s' = [s EXCEPT !.delivered = TRUE]
Arrives == s.delivered

\* Conflict or ambiguous read-back leaves the cleanup fence in place.
\* A confirmed absence can retire a receipt without deleting anything.
ReleaseLog ==
    /\ s.phase = "cleanup" /\ Arrives /\ s.owned
    /\ s.log \in {None, "ours"}
    /\ s' = [s EXCEPT !.removed = s.log, !.log = None, !.owned = FALSE]

DeleteStack ==
    /\ s.phase = "cleanup" /\ Arrives
    /\ ~s.owned
    /\ s' = [s EXCEPT !.phase = "deleted", !.deleted = s.deleting, !.made = FALSE]

Next ==
    \/ \E pair \in Pairs : Create(pair) \/ Execute(pair) \/ Cancel(pair.change)
    \/ \E reply \in Checks : Confirm(reply)
    \/ \E policy \in Policies : Validate(policy)
    \/ Put \/ Resume \/ Verify \/ NoAnswer \/ Commit \/ Abort
    \/ \E replacement \in {None, "other"} : Drift(replacement)
    \/ \E target \in Stacks : BeginDelete(target)
    \/ Refuse \/ Deliver \/ ReleaseLog \/ DeleteStack
    \/ UNCHANGED s

TypeOK ==
    s \in [phase : Phases, plan : Pairs \cup {EmptyPair}, executed : Pairs \cup {EmptyPair},
           made : BOOLEAN, runs : 0..2, lost : BOOLEAN, delivered : BOOLEAN,
           check : Checks \cup {EmptyCheck}, policy : Policies \cup {None},
           prior : Existing, log : Logs, wrote : BOOLEAN, observed : Logs, owned : BOOLEAN,
           visible : SUBSET Facets, cause : {None, "refusal", "deletion", "silence"}, deleting : Stacks \cup {None}, removed : Logs,
           deleted : Stacks \cup {None}]

BoundChangeIdentity ==
    /\ s.plan \in {EmptyPair, Local}
    /\ (s.executed # EmptyPair => s.executed = Local /\ s.executed = s.plan)

ExecutedOnce == s.runs <= 1

\* A plan ends only if the backend has nothing of its stack.
NoForgottenStack == s.phase \in {"cancelled", "deleted"} => ~s.made

DeliveredDeletion == s.removed # None \/ s.phase = "deleted" => s.delivered

ReadyPhysicalBindings ==
    (s.phase \in {"bound", "prepared", "written", "verified", "live"} \/ s.wrote)
       => s.check = Expected /\ s.executed = Local /\ s.runs > 0

PrevalidatedPolicy ==
    (s.phase \in {"prepared", "written", "verified", "live"} \/ s.wrote)
       => s.policy = "valid"

NoCrossAdoption ==
    s.prior # None => ~s.wrote /\ ~s.owned /\ s.log = s.prior

VerifiedLoggingOwner ==
    /\ (s.owned => s.wrote)
    /\ (s.phase \in {"verified", "live"} => s.owned /\ s.observed = "ours")

\* A log of this plan always has a receipt that its deletion will work off.
NoForgottenLog == s.log = "ours" => s.owned

SilenceKeepsStack ==
    s.phase \in {"cleanup", "deleted"} => s.cause \in {"refusal", "deletion"}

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
    s.removed # None => s.removed = "ours" /\ s.wrote

FencedStackDeletion ==
    /\ (s.deleting # None => s.deleting = Local.stack /\ s.plan = Local)
    /\ (s.phase = "deleted" => s.deleted = Local.stack /\ ~s.owned)
=========================================================================
