------------------------- MODULE RoutedPoolMFA --------------------------
EXTENDS TLC

\* A single inline creation. The physical binding and client inventory
\* summarize the backend's replies before a policy write is allowed.
None == "none"
Modes == {"ON", "OPTIONAL"}
Plans == {"eligible", "disabled", "indirect", "update", "mixed-factors"}
Bindings == {"new", "existing", "foreign-stack", "wrong-pool", "wrong-region"}
Inventory == {"empty", "occupied", "incomplete"}
Replies == [mode : Modes \cup {"OFF"}, software : BOOLEAN, extra : BOOLEAN]
Phases == {"start", "unproven", "creating", "bound", "empty", "reading", "live", "cleanup", "removed"}
NoReply == [mode |-> "OFF", software |-> FALSE, extra |-> FALSE]
VARIABLE s

Init ==
    \E requested \in Modes :
        s = [phase |-> "start", mode |-> requested, plan |-> None, named |-> FALSE,
             pool |-> None, clients |-> None, write |-> None,
             read |-> NoReply, parent |-> None, cause |-> None, visible |-> FALSE]

\* Only an answer names the stack. Without one the same creation is sent again.
Create(plan) ==
    /\ s.phase \in {"start", "unproven"}
    /\ plan = "eligible"
    /\ \E named \in BOOLEAN :
         s' = [s EXCEPT !.phase = IF named THEN "creating" ELSE "unproven", !.plan = plan, !.named = named]

Abort(cause) == [s EXCEPT !.phase = "cleanup", !.parent = "created-stack", !.cause = cause]

\* An answer that is missing, cut or about something else leaves the pool
\* unknown, not wrong. The next request for the stack repeats every step for a
\* pool that is not live yet.
Unanswered == [s EXCEPT !.phase = "bound", !.clients = None, !.write = None]

Bind(pool) ==
    /\ s.phase = "creating"
    /\ s' = IF pool = "new"
            THEN [s EXCEPT !.pool = pool, !.phase = "bound"]
            ELSE IF pool = "foreign-stack" THEN s ELSE Abort("refusal")

Check(clients) ==
    /\ s.phase = "bound"
    /\ s' = IF clients = "empty"
            THEN [s EXCEPT !.clients = clients, !.phase = "empty"]
            ELSE IF clients = "incomplete" THEN Unanswered ELSE Abort("refusal")

SetPolicy(ack) ==
    /\ s.phase = "empty"
    /\ s' = IF ack = "accepted"
            THEN [s EXCEPT !.write = ack, !.phase = "reading"]
            ELSE IF ack = "unanswered" THEN Unanswered ELSE Abort("refusal")

ReadPolicy(reply) ==
    /\ s.phase = "reading"
    /\ s' = IF reply.mode = s.mode /\ reply.software /\ ~reply.extra
            THEN [s EXCEPT !.read = reply, !.phase = "live", !.visible = TRUE]
            ELSE Abort("refusal")

\* Cleanup can fail repeatedly. A refusal cannot retire the parent.
Cleanup(ok) ==
    /\ s.phase = "cleanup"
    /\ s' = IF ok THEN [s EXCEPT !.phase = "removed"] ELSE s

Next ==
    \/ \E plan \in Plans : Create(plan)
    \/ \E pool \in Bindings : Bind(pool)
    \/ \E clients \in Inventory : Check(clients)
    \/ \E ack \in {"accepted", "denied", "unanswered"} : SetPolicy(ack)
    \/ \E reply \in Replies : ReadPolicy(reply)
    \/ s.phase = "reading" /\ s' \in {Unanswered, Abort("refusal")}
    \* A caller can delete the stack while it waits for an answer.
    \/ s.phase \in {"creating", "bound"} /\ s' = Abort("deletion")
    \/ \E ok \in BOOLEAN : Cleanup(ok)
    \/ UNCHANGED s

TypeOK ==
    s \in [phase : Phases, mode : Modes, plan : Plans \cup {None}, named : BOOLEAN,
           pool : Bindings \cup {None}, clients : Inventory \cup {None},
           write : {None, "accepted", "denied", "unanswered"}, read : Replies,
           parent : {None, "created-stack", "other-stack"},
           cause : {None, "refusal", "deletion", "silence"}, visible : BOOLEAN]

ExplicitCreate == s.phase # "start" => s.plan = "eligible"
NewPoolOnly == s.phase \in {"bound", "empty", "reading", "live"} => s.pool = "new"
EmptyInventory == s.phase \in {"empty", "reading", "live"} => s.clients = "empty"
AcknowledgedWrite == s.phase \in {"reading", "live"} => s.write = "accepted"
ExactReadback ==
    s.visible => s.phase = "live" /\ s.read = [mode |-> s.mode, software |-> TRUE, extra |-> FALSE]
RollbackFence ==
    s.phase \in {"cleanup", "removed"} => s.named /\ s.parent = "created-stack" /\ ~s.visible
SilenceKeepsStack ==
    s.phase \in {"cleanup", "removed"} => s.cause \in {"refusal", "deletion"}
=========================================================================
