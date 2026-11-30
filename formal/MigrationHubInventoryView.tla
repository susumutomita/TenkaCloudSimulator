---------------------- MODULE MigrationHubInventoryView ----------------------
EXTENDS Naturals
\* One selected app/task, a replacement selection and two distinct request
\* owners in the same scope. The native mutation and refresh have separate effects.
Scopes == {"teamA-taskA","teamB-taskB"}
VARIABLES scope,owner,pending,displayed,accepted,response,success,matching,submitted,wrote
vars == <<scope,owner,pending,displayed,accepted,response,success,matching,submitted,wrote>>
Init == /\ scope="teamA-taskA" /\ owner=0 /\ pending=TRUE /\ displayed="" /\ accepted=FALSE
        /\ response="" /\ success=FALSE /\ matching=FALSE /\ submitted=FALSE /\ wrote=FALSE
Select(s) == /\ scope'=s /\ owner'=1-owner /\ pending'=TRUE /\ displayed'=""
             /\ accepted'=FALSE /\ submitted'=FALSE
             /\ UNCHANGED <<response,success,matching,wrote>>
Deliver(s,id,ok) ==
 /\ accepted'=(pending /\ s=scope /\ id=owner /\ ok)
 /\ displayed'=(IF accepted' THEN s ELSE displayed)
 /\ pending'=(IF s=scope /\ id=owner THEN FALSE ELSE pending)
 /\ response'=s /\ success'=ok /\ matching'=(id=owner) /\ submitted'=FALSE
 /\ UNCHANGED <<scope,owner,wrote>>
Submit == /\ submitted'=TRUE /\ wrote'=(~pending /\ displayed=scope)
          /\ accepted'=FALSE /\ UNCHANGED <<scope,owner,pending,displayed,response,success,matching>>
Next == \/ \E s \in Scopes: Select(s)
        \/ \E s \in Scopes,id \in {0,1},ok \in BOOLEAN: Deliver(s,id,ok)
        \/ Submit
TypeOK == /\ scope \in Scopes /\ displayed \in Scopes\cup{""} /\ owner \in {0,1} /\ pending \in BOOLEAN
CurrentScope == displayed="" \/ displayed=scope
MatchingResponse == accepted => response=scope
SuccessfulRead == accepted => success
ActiveOwner == accepted => matching
Readback == accepted => displayed=response
BoundWrite == submitted => (wrote=(~pending /\ displayed=scope))
====
