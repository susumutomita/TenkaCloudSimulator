------------------------- MODULE RePostAccessBoundary -------------------------
EXTENDS Naturals
\* Two spaces and one caller who is authorized for s1 only. A role grant or
\* revocation is accepted only when the caller is authorized for the space and
\* the space exists; roles belong to the space record and go with it.
VARIABLES exists, held, lastWrite
vars == <<exists,held,lastWrite>>
Spaces == {"s1","s2"}
Allowed == {"s1"}
Init == /\ exists=[s \in Spaces |-> FALSE] /\ held=[s \in Spaces |-> FALSE] /\ lastWrite="none"
Create(s) == /\ ~exists[s] /\ exists'=[exists EXCEPT ![s]=TRUE] /\ held'=[held EXCEPT ![s]=FALSE]
             /\ lastWrite'="none"
Delete(s) == /\ exists[s] /\ exists'=[exists EXCEPT ![s]=FALSE] /\ held'=[held EXCEPT ![s]=FALSE]
             /\ lastWrite'="none"
Grant(s) == /\ s \in Allowed /\ exists[s] /\ held'=[held EXCEPT ![s]=TRUE]
            /\ lastWrite'=s /\ UNCHANGED exists
Revoke(s) == /\ s \in Allowed /\ exists[s] /\ held'=[held EXCEPT ![s]=FALSE]
             /\ lastWrite'=s /\ UNCHANGED exists
Next == \E s \in Spaces: Create(s) \/ Delete(s) \/ Grant(s) \/ Revoke(s)
TypeOK == /\ exists \in [Spaces -> BOOLEAN] /\ held \in [Spaces -> BOOLEAN] /\ lastWrite \in Spaces \cup {"none"}
OnlyAuthorizedWrite == lastWrite \in Allowed \cup {"none"}
RolesBelongToASpace == \A s \in Spaces: held[s] => exists[s]
====
