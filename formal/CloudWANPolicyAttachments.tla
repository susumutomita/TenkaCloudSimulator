---------------------------- MODULE CloudWANPolicyAttachments ----------------------------
\* Policy versions and VPC attachments of one AWS Cloud WAN core network.
\* Three version numbers, two edge locations (a policy version holds a
\* non-empty set of them), two attachments and requests that are authorized
\* or denied. A policy version is READY_TO_EXECUTE, EXECUTION_SUCCEEDED,
\* OUT_OF_DATE or deleted; LIVE names the executed one. A refused request
\* must leave the state as it was.
EXTENDS Naturals, FiniteSets

V == 1..3
Edges == {"r1", "r2"}
Policies == SUBSET Edges \ {{}}
A == {"a1", "a2"}
VerStates == {"none", "ready", "done", "outdated", "deleted"}
AttStates == {"none", "pending", "available", "rejected"}
NoAttachment == [st |-> "none", edge |-> "r1"]

VARIABLES st, prev, outcome

vars == <<st, prev, outcome>>

State == [n: 0..3, live: 0..3,
          ver: [V -> VerStates], doc: [V -> Policies],
          att: [A -> [st: AttStates, edge: Edges]]]

Init ==
    /\ st = [n |-> 0, live |-> 0, ver |-> [v \in V |-> "none"], doc |-> [v \in V |-> Edges],
             att |-> [a \in A |-> NoAttachment]]
    /\ prev = st
    /\ outcome = "ok"

\* A request commits its change only when it is authorized and valid.
Step(permit, valid, next) ==
    /\ prev' = st
    /\ outcome' = IF permit /\ valid THEN "ok" ELSE "refused"
    /\ st' = IF permit /\ valid THEN next ELSE st

Used(a) == st.att[a].st # "none"

\* PutCoreNetworkPolicy and RestoreCoreNetworkPolicyVersion: the next number.
Put(d, permit) ==
    Step(permit, st.n < 3,
         [st EXCEPT !.n = st.n + 1, !.ver[st.n + 1] = "ready", !.doc[st.n + 1] = d])

Restore(v, permit) ==
    Step(permit, st.n < 3 /\ st.ver[v] \notin {"none", "deleted"},
         [st EXCEPT !.n = st.n + 1, !.ver[st.n + 1] = "ready", !.doc[st.n + 1] = st.doc[v]])

\* ExecuteCoreNetworkChangeSet: only a READY_TO_EXECUTE version whose edges
\* keep every attachment; the other ready versions become OUT_OF_DATE.
Execute(v, permit) ==
    Step(permit, st.ver[v] = "ready" /\ \A a \in A : Used(a) => st.att[a].edge \in st.doc[v],
         [st EXCEPT !.live = v,
                    !.ver = [w \in V |-> IF w = v THEN "done"
                                         ELSE IF st.ver[w] = "ready" THEN "outdated" ELSE st.ver[w]]])

\* DeleteCoreNetworkPolicyVersion: any version except LIVE.
DeleteVersion(v, permit) ==
    Step(permit, st.ver[v] \notin {"none", "deleted"} /\ v # st.live,
         [st EXCEPT !.ver[v] = "deleted"])

\* CreateVpcAttachment needs a LIVE policy with an edge at the VPC Region.
Attach(a, e, accept, permit) ==
    Step(permit, ~Used(a) /\ st.live # 0 /\ e \in st.doc[st.live],
         [st EXCEPT !.att[a] = [st |-> IF accept THEN "pending" ELSE "available", edge |-> e]])

Accept(a, permit) ==
    Step(permit, st.att[a].st = "pending", [st EXCEPT !.att[a].st = "available"])

Reject(a, permit) ==
    Step(permit, st.att[a].st = "pending", [st EXCEPT !.att[a].st = "rejected"])

Detach(a, permit) ==
    Step(permit, Used(a), [st EXCEPT !.att[a] = NoAttachment])

Next ==
    \E permit \in BOOLEAN :
        \/ \E d \in Policies : Put(d, permit)
        \/ \E v \in V : Restore(v, permit) \/ Execute(v, permit) \/ DeleteVersion(v, permit)
        \/ \E a \in A, e \in Edges, accept \in BOOLEAN : Attach(a, e, accept, permit)
        \/ \E a \in A : Accept(a, permit) \/ Reject(a, permit) \/ Detach(a, permit)

TypeOK == st \in State /\ prev \in State /\ outcome \in {"ok", "refused"}

\* Version numbers are handed out in order and never reused.
Numbering == \A v \in V : (v <= st.n) = (st.ver[v] # "none")
DeletedStaysDeleted == \A v \in V : prev.ver[v] = "deleted" => st.ver[v] = "deleted"

\* LIVE is an executed version that still exists.
LiveExecuted == st.live # 0 => st.ver[st.live] = "done"

\* After an execution no older version waits to be executed.
ReadyNewerThanLive == \A v \in V : st.ver[v] = "ready" => v > st.live

\* Every attachment sits on an edge location of the LIVE policy.
EdgesInUse == \A a \in A : Used(a) => st.live # 0 /\ st.att[a].edge \in st.doc[st.live]

\* Only a pending attachment is accepted or rejected.
AttachmentTransitions ==
    \A a \in A : prev.att[a].st \in {"available", "rejected"} => st.att[a].st \in {prev.att[a].st, "none"}

\* A denied or invalid request changes nothing.
FailedWriteFrame == outcome = "refused" => st = prev
=============================================================================
