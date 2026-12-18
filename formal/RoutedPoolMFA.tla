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
Phases == {"start", "creating", "bound", "empty", "reading", "live", "cleanup", "removed"}
VARIABLE s

Init ==
    \E requested \in Modes :
        s = [phase |-> "start", mode |-> requested, plan |-> None,
             pool |-> None, clients |-> None, write |-> None,
             read |-> [mode |-> "OFF", software |-> FALSE, extra |-> FALSE], parent |-> None, visible |-> FALSE]

Create(plan) ==
    /\ s.phase = "start"
    /\ plan = "eligible"
    /\ s' = [s EXCEPT !.phase = "creating", !.plan = plan]

Abort == [s EXCEPT !.phase = "cleanup", !.parent = "created-stack"]

Bind(pool) ==
    /\ s.phase = "creating"
    /\ s' = IF pool = "new"
            THEN [s EXCEPT !.pool = pool, !.phase = "bound"]
            ELSE Abort

Check(clients) ==
    /\ s.phase = "bound"
    /\ s' = IF clients = "empty"
            THEN [s EXCEPT !.clients = clients, !.phase = "empty"]
            ELSE Abort

SetPolicy(ack) ==
    /\ s.phase = "empty"
    /\ s' = IF ack = "accepted"
            THEN [s EXCEPT !.write = ack, !.phase = "reading"]
            ELSE Abort

ReadPolicy(reply) ==
    /\ s.phase = "reading"
    /\ s' = IF reply.mode = s.mode /\ reply.software /\ ~reply.extra
            THEN [s EXCEPT !.read = reply, !.phase = "live", !.visible = TRUE]
            ELSE Abort

\* Cleanup can fail repeatedly. A refusal cannot retire the parent.
Cleanup(ok) ==
    /\ s.phase = "cleanup"
    /\ s' = IF ok THEN [s EXCEPT !.phase = "removed"] ELSE s

Next ==
    \/ \E plan \in Plans : Create(plan)
    \/ \E pool \in Bindings : Bind(pool)
    \/ \E clients \in Inventory : Check(clients)
    \/ \E ack \in {"accepted", "denied"} : SetPolicy(ack)
    \/ \E reply \in Replies : ReadPolicy(reply)
    \/ s.phase = "reading" /\ s' = Abort
    \/ \E ok \in BOOLEAN : Cleanup(ok)
    \/ UNCHANGED s

TypeOK ==
    s \in [phase : Phases, mode : Modes, plan : Plans \cup {None},
           pool : Bindings \cup {None}, clients : Inventory \cup {None},
           write : {None, "accepted", "denied"}, read : Replies,
           parent : {None, "created-stack", "other-stack"}, visible : BOOLEAN]

ExplicitCreate == s.phase # "start" => s.plan = "eligible"
NewPoolOnly == s.phase \in {"bound", "empty", "reading", "live"} => s.pool = "new"
EmptyInventory == s.phase \in {"empty", "reading", "live"} => s.clients = "empty"
AcknowledgedWrite == s.phase \in {"reading", "live"} => s.write = "accepted"
ExactReadback ==
    s.visible => s.phase = "live" /\ s.read = [mode |-> s.mode, software |-> TRUE, extra |-> FALSE]
RollbackFence ==
    s.phase \in {"cleanup", "removed"} => s.parent = "created-stack" /\ ~s.visible
=========================================================================
