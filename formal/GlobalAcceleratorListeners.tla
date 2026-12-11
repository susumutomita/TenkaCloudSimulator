---------------------------- MODULE GlobalAcceleratorListeners ----------------------------
\* Listeners and endpoint groups of AWS Global Accelerator standard accelerators.
\* One standard and one custom routing accelerator, two listeners holding one
\* port each, one endpoint group Region, an endpoint quota of one and port
\* overrides with one endpoint port. Every request is authorized or denied and
\* valid or invalid; a refused request must leave the state as it was.
EXTENDS Naturals

Accs == {"std", "cus"}
Kind == [a \in Accs |-> IF a = "std" THEN "standard" ELSE "custom"]
L == {"l1", "l2"}
Ports == {1, 2, 3}
MaxEndpoints == 1

NoListener == [live |-> FALSE, acc |-> "std", port |-> 1]
NoGroup == [n |-> 0, eps |-> 0, ovr |-> 0]

VARIABLES st, prev, outcome

vars == <<st, prev, outcome>>

State == [acc: [Accs -> BOOLEAN],
          lis: [L -> [live: BOOLEAN, acc: Accs, port: Ports]],
          grp: [L -> [n: 0..2, eps: 0..2, ovr: 0..3]]]

Init ==
    /\ st = [acc |-> [a \in Accs |-> TRUE], lis |-> [l \in L |-> NoListener], grp |-> [l \in L |-> NoGroup]]
    /\ prev = st
    /\ outcome = "ok"

\* A request commits its change only when it is authorized and valid.
Step(permit, valid, next) ==
    /\ prev' = st
    /\ outcome' = IF permit /\ valid THEN "ok" ELSE "refused"
    /\ st' = IF permit /\ valid THEN next ELSE st

Live(l) == st.lis[l].live
PortTaken(a, p, self) == \E m \in L : m # self /\ Live(m) /\ st.lis[m].acc = a /\ st.lis[m].port = p
OverrideUses(a, p) == \E m \in L : Live(m) /\ st.lis[m].acc = a /\ st.grp[m].n > 0 /\ st.grp[m].ovr = p
ListenerPortIn(a, p) == \E m \in L : Live(m) /\ st.lis[m].acc = a /\ st.lis[m].port = p

CreateAccelerator(a, permit) ==
    Step(permit, ~st.acc[a], [st EXCEPT !.acc[a] = TRUE])

DeleteAccelerator(a, permit) ==
    Step(permit, st.acc[a] /\ ~\E m \in L : Live(m) /\ st.lis[m].acc = a,
         [st EXCEPT !.acc[a] = FALSE])

CreateListener(l, a, p, permit) ==
    Step(permit, ~Live(l) /\ st.acc[a] /\ Kind[a] = "standard" /\ ~PortTaken(a, p, l) /\ ~OverrideUses(a, p),
         [st EXCEPT !.lis[l] = [live |-> TRUE, acc |-> a, port |-> p]])

UpdateListener(l, p, permit) ==
    Step(permit, Live(l) /\ ~PortTaken(st.lis[l].acc, p, l) /\ ~OverrideUses(st.lis[l].acc, p),
         [st EXCEPT !.lis[l].port = p])

DeleteListener(l, permit) ==
    Step(permit, Live(l) /\ st.grp[l].n = 0, [st EXCEPT !.lis[l] = NoListener])

CreateEndpointGroup(l, permit) ==
    Step(permit, Live(l) /\ st.grp[l].n = 0, [st EXCEPT !.grp[l].n = st.grp[l].n + 1])

AddEndpoint(l, permit) ==
    Step(permit, st.grp[l].n > 0 /\ st.grp[l].eps < MaxEndpoints, [st EXCEPT !.grp[l].eps = st.grp[l].eps + 1])

RemoveEndpoint(l, permit) ==
    Step(permit, st.grp[l].n > 0 /\ st.grp[l].eps > 0, [st EXCEPT !.grp[l].eps = st.grp[l].eps - 1])

SetOverride(l, e, permit) ==
    Step(permit, st.grp[l].n > 0 /\ ~ListenerPortIn(st.lis[l].acc, e), [st EXCEPT !.grp[l].ovr = e])

DeleteEndpointGroup(l, permit) ==
    Step(permit, st.grp[l].n > 0, [st EXCEPT !.grp[l] = NoGroup])

Next ==
    \E permit \in BOOLEAN :
        \/ \E a \in Accs : CreateAccelerator(a, permit) \/ DeleteAccelerator(a, permit)
        \/ \E l \in L, a \in Accs, p \in Ports : CreateListener(l, a, p, permit)
        \/ \E l \in L, p \in Ports : UpdateListener(l, p, permit) \/ SetOverride(l, p, permit)
        \/ \E l \in L : \/ DeleteListener(l, permit) \/ CreateEndpointGroup(l, permit)
                        \/ AddEndpoint(l, permit) \/ RemoveEndpoint(l, permit) \/ DeleteEndpointGroup(l, permit)

TypeOK == st \in State /\ prev \in State /\ outcome \in {"ok", "refused"}

\* A listener belongs to a live standard accelerator.
ListenerParent == \A l \in L : Live(l) => st.acc[st.lis[l].acc] /\ Kind[st.lis[l].acc] = "standard"

\* An endpoint group belongs to a live listener.
GroupParent == \A l \in L : st.grp[l].n > 0 => Live(l)

\* A listener has at most one endpoint group in a Region.
OneGroupPerRegion == \A l \in L : st.grp[l].n <= 1

\* Ports are unique for the accelerator.
UniquePorts == \A l, m \in L : l # m /\ Live(l) /\ Live(m) /\ st.lis[l].acc = st.lis[m].acc => st.lis[l].port # st.lis[m].port

\* An endpoint group holds at most the endpoint quota.
EndpointQuota == \A l \in L : st.grp[l].eps <= MaxEndpoints

\* Endpoint ports of port overrides stay outside the accelerator's listener ports.
OverridesOutsideListeners ==
    \A l, m \in L : Live(l) /\ st.grp[l].n > 0 /\ st.grp[l].ovr # 0 /\ Live(m) /\ st.lis[m].acc = st.lis[l].acc
        => st.grp[l].ovr # st.lis[m].port

\* A denied or invalid request changes nothing.
FailedWriteFrame == outcome = "refused" => st = prev
=============================================================================
