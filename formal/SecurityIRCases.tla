------------------------------ MODULE SecurityIRCases ------------------------------
EXTENDS Naturals, FiniteSets
VARIABLES member, cases, prior, op, tgt, permit, peer
vars == <<member,cases,prior,op,tgt,permit,peer>>
CaseIds == {1,2,3}
Quota == 2
Baseline == [c \in CaseIds |-> "none"]
Statuses == {"none","Submitted","Detection","Containment","PostIncident","Closed"}
Allowed(from,to) ==
  \/ (from="Submitted" /\ to \in {"Detection","Containment","PostIncident"})
  \/ (from="Detection" /\ to \in {"Containment","PostIncident"})
  \/ (from="Containment" /\ to \in {"Detection","PostIncident"})
  \/ (from="PostIncident" /\ to \in {"Containment","Detection"})
ActiveCount(f) == Cardinality({c \in CaseIds : f[c] \notin {"none","Closed"}})
Init == /\ member \in {"active","cancelled","none"} /\ cases=Baseline /\ prior=Baseline
        /\ op="none" /\ tgt=0 /\ permit=FALSE /\ peer=Baseline

Create(c,auth,valid,durable,resolver) ==
  LET legit == auth="allow" /\ valid /\ durable /\ resolver="Self" /\ member="active" /\ cases[c]="none" /\ ActiveCount(cases) < Quota
      ok == auth="allow" /\ valid /\ durable /\ resolver="Self" /\ member="active" /\ cases[c]="none" /\ ActiveCount(cases) < Quota
  IN /\ op'="create" /\ tgt'=c /\ prior'=cases /\ permit'=legit
     /\ cases'=IF ok THEN [cases EXCEPT ![c]="Submitted"] ELSE cases
     /\ UNCHANGED <<member,peer>>

Move(c,to,auth,valid,durable) ==
  LET legit == auth="allow" /\ valid /\ durable /\ Allowed(cases[c],to)
      ok == auth="allow" /\ valid /\ durable /\ Allowed(cases[c],to)
  IN /\ op'="move" /\ tgt'=c /\ prior'=cases /\ permit'=legit
     /\ cases'=IF ok THEN [cases EXCEPT ![c]=to] ELSE cases
     /\ UNCHANGED <<member,peer>>

Close(c,auth,durable) ==
  LET legit == auth="allow" /\ durable /\ cases[c] \notin {"none","Closed"}
      ok == auth="allow" /\ durable /\ cases[c] \notin {"none","Closed"}
  IN /\ op'="close" /\ tgt'=c /\ prior'=cases /\ permit'=legit
     /\ cases'=IF ok THEN [cases EXCEPT ![c]="Closed"] ELSE cases
     /\ UNCHANGED <<member,peer>>

Next == \/ \E c \in CaseIds, a \in {"allow","deny","implicit"}, v,d \in BOOLEAN, r \in {"Self","AWS"} :
              Create(c,a,v,d,r)
        \/ \E c \in CaseIds, t \in {"Submitted","Detection","Containment","PostIncident"},
              a \in {"allow","deny","implicit"}, v,d \in BOOLEAN : Move(c,t,a,v,d)
        \/ \E c \in CaseIds, a \in {"allow","deny","implicit"}, d \in BOOLEAN : Close(c,a,d)
        \/ UNCHANGED vars
TypeOK == /\ member \in {"active","cancelled","none"} /\ permit \in BOOLEAN
          /\ cases \in [CaseIds -> Statuses] /\ prior \in [CaseIds -> Statuses]
FailedWriteFrame == (op # "none" /\ ~permit) => cases=prior
QuotaBound == ActiveCount(cases) <= Quota
CreateNeedsActiveMembership == (op="create" /\ permit) => member="active"
ClosedIsFinal == \A c \in CaseIds : prior[c]="Closed" => cases[c]="Closed"
DocumentedTransitions == (op="move" /\ permit) => Allowed(prior[tgt],cases[tgt])
CloseIsClosed == (op="close" /\ permit) => cases[tgt]="Closed"
PeerFrame == peer=Baseline
==============================================================================
