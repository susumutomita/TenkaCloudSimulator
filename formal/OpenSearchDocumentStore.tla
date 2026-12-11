----------------------- MODULE OpenSearchDocumentStore -----------------------
EXTENDS Naturals
VARIABLES dom, cnt, idx, docs, prior, last, shown
vars == <<dom,cnt,idx,docs,prior,last,shown>>
R == {1,2}
D == {1,2}
MaxCreations == 2
Kinds == {"none","createDomain","deleteDomain","createIndex","deleteIndex","put","remove","search"}
State == <<dom,idx,docs>>
Init == /\ dom=[r \in R |-> 0] /\ cnt=[r \in R |-> 0] /\ idx=[r \in R |-> FALSE]
        /\ docs=[r \in R |-> {}] /\ prior=State /\ shown={}
        /\ last=[kind |-> "none", r |-> 1, ep |-> 0, allow |-> TRUE, mapped |-> TRUE, ok |-> FALSE]
Record(k,r,ep,allow,mapped,ok) ==
  /\ prior'=State
  /\ last'=[kind |-> k, r |-> r, ep |-> ep, allow |-> allow, mapped |-> mapped, ok |-> ok]

CreateDomain(r,allow) ==
  LET ok == allow /\ dom[r]=0
  IN /\ cnt[r] < MaxCreations
     /\ cnt'=IF ok THEN [cnt EXCEPT ![r]=cnt[r]+1] ELSE cnt
     /\ dom'=IF ok THEN [dom EXCEPT ![r]=cnt[r]+1] ELSE dom
     /\ Record("createDomain",r,0,allow,TRUE,ok) /\ UNCHANGED <<idx,docs,shown>>
DeleteDomain(r,allow) ==
  LET ok == allow /\ dom[r]#0
  IN /\ dom'=IF ok THEN [dom EXCEPT ![r]=0] ELSE dom
     /\ idx'=IF ok THEN [idx EXCEPT ![r]=FALSE] ELSE idx
     /\ docs'=IF ok THEN [docs EXCEPT ![r]={}] ELSE docs
     /\ Record("deleteDomain",r,0,allow,TRUE,ok) /\ UNCHANGED <<cnt,shown>>
CreateIndex(r,allow) ==
  LET ok == allow /\ dom[r]#0 /\ ~idx[r]
  IN /\ idx'=IF ok THEN [idx EXCEPT ![r]=TRUE] ELSE idx
     /\ Record("createIndex",r,0,allow,TRUE,ok) /\ UNCHANGED <<dom,cnt,docs,shown>>
DeleteIndex(r,allow) ==
  LET ok == allow /\ dom[r]#0 /\ idx[r]
  IN /\ idx'=IF ok THEN [idx EXCEPT ![r]=FALSE] ELSE idx
     /\ docs'=IF ok THEN [docs EXCEPT ![r]={}] ELSE docs
     /\ Record("deleteIndex",r,0,allow,TRUE,ok) /\ UNCHANGED <<dom,cnt,shown>>
Served(r,ep) == ep#0 /\ ep=dom[r] /\ idx[r]
Put(r,ep,d,allow,mapped) ==
  LET ok == allow /\ Served(r,ep) /\ mapped
  IN /\ docs'=IF ok THEN [docs EXCEPT ![r]=docs[r] \cup {d}] ELSE docs
     /\ Record("put",r,ep,allow,mapped,ok) /\ UNCHANGED <<dom,cnt,idx,shown>>
Remove(r,ep,d,allow) ==
  LET ok == allow /\ Served(r,ep) /\ d \in docs[r]
  IN /\ docs'=IF ok THEN [docs EXCEPT ![r]=docs[r] \ {d}] ELSE docs
     /\ Record("remove",r,ep,allow,TRUE,ok) /\ UNCHANGED <<dom,cnt,idx,shown>>
Search(r,ep,allow) ==
  LET ok == allow /\ Served(r,ep)
  IN /\ shown'=IF ok THEN docs[r] ELSE {}
     /\ Record("search",r,ep,allow,TRUE,ok) /\ UNCHANGED <<dom,cnt,idx,docs>>
Next == \E r \in R, allow \in BOOLEAN :
          \/ CreateDomain(r,allow) \/ DeleteDomain(r,allow)
          \/ CreateIndex(r,allow) \/ DeleteIndex(r,allow)
          \/ \E ep \in 0..MaxCreations :
               \/ Search(r,ep,allow)
               \/ \E d \in D : Remove(r,ep,d,allow) \/ \E m \in BOOLEAN : Put(r,ep,d,allow,m)

Endpoint == last.kind \in {"put","remove","search"}
TypeOK == /\ dom \in [R -> 0..MaxCreations] /\ cnt \in [R -> 0..MaxCreations]
          /\ idx \in [R -> BOOLEAN] /\ docs \in [R -> SUBSET D] /\ shown \subseteq D
          /\ last.kind \in Kinds
IndexNeedsDomain == \A r \in R : idx[r] => dom[r]#0
DocsNeedIndex == \A r \in R : docs[r]#{} => idx[r]
EndpointNeverReused == \A r \in R : dom[r]#0 => dom[r]=cnt[r]
DeniedChangesNothing == ~last.allow => (State=prior /\ (last.kind="search" => shown={}))
StaleEndpointServesNothing ==
  (Endpoint /\ last.ep # prior[1][last.r]) => (State=prior /\ (last.kind="search" => shown={}))
StrictMapping == (last.kind="put" /\ ~last.mapped) => State=prior
RegionFrame == \A r \in R : r # last.r =>
  (dom[r]=prior[1][r] /\ idx[r]=prior[2][r] /\ docs[r]=prior[3][r])
SearchShowsStored == (last.kind="search" /\ last.ok) => shown=docs[last.r]
=============================================================================
