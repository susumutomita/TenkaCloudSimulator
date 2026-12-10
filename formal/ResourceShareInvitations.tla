---------------------- MODULE ResourceShareInvitations ----------------------
EXTENDS Naturals, FiniteSets
VARIABLES assoc, inv, final, op, ok, prior, peer
vars == <<assoc,inv,final,op,ok,prior,peer>>
Principals == {"self","other"}
Baseline == [p \in Principals |-> "none"]
PeerBaseline == << {}, Baseline >>
Pending(f) == Cardinality({p \in Principals : f[p]="PENDING"})
Init == /\ assoc={} /\ inv=Baseline /\ final=Baseline /\ op="none" /\ ok=TRUE
        /\ prior = << {}, Baseline >> /\ peer=PeerBaseline

Associate(p,valid) ==
  LET fresh == p \notin assoc
      good == valid /\ (~fresh \/ Pending(inv) < 1)
  IN /\ op'="associate" /\ ok'=good /\ prior' = <<assoc,inv>>
     /\ assoc'=IF good THEN assoc \cup {p} ELSE assoc
     /\ inv'=IF good /\ fresh THEN [inv EXCEPT ![p]="PENDING"] ELSE inv
     /\ UNCHANGED <<final,peer>>

Disassociate(p,valid) ==
  LET good == valid /\ p \in assoc
  IN /\ op'="disassociate" /\ ok'=good /\ prior' = <<assoc,inv>>
     /\ assoc'=IF good THEN assoc \ {p} ELSE assoc
     /\ inv'=IF good THEN [inv EXCEPT ![p]="none"] ELSE inv
     /\ final'=IF good THEN [final EXCEPT ![p]="none"] ELSE final
     /\ UNCHANGED peer

Answer(p,a,valid) ==
  LET good == valid /\ p="self" /\ inv[p]="PENDING"
  IN /\ op'="answer" /\ ok'=good /\ prior' = <<assoc,inv>>
     /\ inv'=IF good THEN [inv EXCEPT ![p]=a] ELSE inv
     /\ final'=IF good /\ inv[p]="PENDING" THEN [final EXCEPT ![p]=a] ELSE final
     /\ UNCHANGED <<assoc,peer>>

DeleteShare == /\ op'="delete" /\ ok'=TRUE /\ prior' = <<assoc,inv>>
               /\ assoc'={} /\ inv'=Baseline /\ final'=Baseline
               /\ UNCHANGED peer

Next == (\E p \in Principals, v \in BOOLEAN : Associate(p,v) \/ Disassociate(p,v))
        \/ (\E p \in Principals, a \in {"ACCEPTED","REJECTED"}, v \in BOOLEAN : Answer(p,a,v))
        \/ DeleteShare
TypeOK == /\ assoc \subseteq Principals /\ ok \in BOOLEAN
          /\ inv \in [Principals -> {"none","PENDING","ACCEPTED","REJECTED"}]
          /\ final \in [Principals -> {"none","ACCEPTED","REJECTED"}]
InvitationMatchesAssociation == \A p \in Principals : (inv[p]="none") <=> (p \notin assoc)
ForeignInvitationUnanswered == inv["other"] \in {"none","PENDING"}
AnswerOnce == \A p \in Principals : inv[p] \in {"ACCEPTED","REJECTED"} => inv[p]=final[p]
PendingQuota == Pending(inv) <= 1
RefusedFrame == ~ok => <<assoc,inv>> = prior
PeerFrame == peer=PeerBaseline
=============================================================================
