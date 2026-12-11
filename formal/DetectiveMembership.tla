------------------------ MODULE DetectiveMembership ------------------------
EXTENDS Naturals, FiniteSets
VARIABLES graph, member, ledger, prior, op
vars == <<graph,member,ledger,prior,op>>
Regions == {"east","west"}
Admin == 0
Accounts == {0,1,2}
Quota == 1
Statuses == {"none","INVITED","FAILED"}
Empty == [a \in Accounts |-> "none"]
State == [graph |-> graph, member |-> member]
Count(m) == Cardinality({a \in Accounts : m[a] # "none"})
Init == /\ graph=[r \in Regions |-> FALSE] /\ member=[r \in Regions |-> Empty]
        /\ ledger={} /\ prior=[graph |-> [r \in Regions |-> FALSE], member |-> [r \in Regions |-> Empty]]
        /\ op=[kind |-> "none", signed |-> "east", target |-> "east", allow |-> TRUE, durable |-> TRUE]

Join(a) == /\ a # Admin /\ ledger'=ledger \cup {a}
           /\ UNCHANGED <<graph,member,prior,op>>
\* The record keeps the decision and the storage outcome themselves, not the
\* guard an action computes from them, so the invariants observe both.
Record(kind,r,t,allow,durable) ==
  /\ prior'=State
  /\ op'=[kind |-> kind, signed |-> r, target |-> t, allow |-> allow, durable |-> durable]

Create(r,allow,durable) ==
  LET createOk == allow /\ durable
  IN /\ Record("create",r,r,allow,durable)
     /\ graph'=IF createOk THEN [graph EXCEPT ![r]=TRUE] ELSE graph
     /\ member'=member
     /\ UNCHANGED ledger

Invite(r,t,S,allow,durable) ==
  LET new == {a \in S : a # Admin /\ member[t][a]="none"}
      fits == Count(member[t])+Cardinality(new) <= Quota
      inviteOk == allow /\ durable /\ r=t /\ graph[t] /\ fits
      verdict(a) == IF a \in ledger THEN "INVITED" ELSE "FAILED"
  IN /\ Record("invite",r,t,allow,durable)
     /\ member'=IF inviteOk THEN [member EXCEPT ![t]=[a \in Accounts |->
                   IF a \in new THEN verdict(a) ELSE member[t][a]]] ELSE member
     /\ UNCHANGED <<graph,ledger>>

Remove(r,t,S,allow,durable) ==
  LET removeOk == allow /\ durable /\ r=t /\ graph[t]
  IN /\ Record("remove",r,t,allow,durable)
     /\ member'=IF removeOk THEN [member EXCEPT ![t]=[a \in Accounts |->
                   IF a \in S THEN "none" ELSE member[t][a]]] ELSE member
     /\ UNCHANGED <<graph,ledger>>

Delete(r,t,allow,durable) ==
  LET deleteOk == allow /\ durable /\ r=t /\ graph[t]
  IN /\ Record("delete",r,t,allow,durable)
     /\ graph'=IF deleteOk THEN [graph EXCEPT ![t]=FALSE] ELSE graph
     /\ member'=IF deleteOk THEN [member EXCEPT ![t]=Empty] ELSE member
     /\ UNCHANGED ledger

Next == \/ (\E a \in Accounts : Join(a))
        \/ (\E r \in Regions, p,d \in BOOLEAN : Create(r,p,d))
        \/ (\E r,t \in Regions, S \in SUBSET Accounts, p,d \in BOOLEAN :
               Invite(r,t,S,p,d) \/ Remove(r,t,S,p,d))
        \/ (\E r,t \in Regions, p,d \in BOOLEAN : Delete(r,t,p,d))
        \/ UNCHANGED vars

TypeOK == /\ graph \in [Regions -> BOOLEAN] /\ member \in [Regions -> [Accounts -> Statuses]]
          /\ ledger \subseteq Accounts /\ op.allow \in BOOLEAN /\ op.durable \in BOOLEAN
MembersNeedGraph == \A r \in Regions : ~graph[r] => member[r]=Empty
QuotaHeld == \A r \in Regions : Count(member[r]) <= Quota
InvitedIsInLedger == \A r \in Regions, a \in Accounts : member[r][a]="INVITED" => a \in ledger
AdministratorIsNoMember == \A r \in Regions : member[r][Admin]="none"
DeniedFrame == ~op.allow => State=prior
StorageFailureFrame == ~op.durable => State=prior
RegionFrame == \A x \in Regions : x # op.signed =>
                  graph[x]=prior.graph[x] /\ member[x]=prior.member[x]
RepeatedCreateFrame == (op.kind="create" /\ prior.graph[op.signed]) => State=prior
KeptMember == op.kind="invite" => \A a \in Accounts :
                  prior.member[op.target][a] # "none" => member[op.target][a]=prior.member[op.target][a]
=============================================================================
