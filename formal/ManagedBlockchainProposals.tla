--------------------- MODULE ManagedBlockchainProposals ---------------------
(* Members, proposals, votes and invitations of Amazon Managed Blockchain   *)
(* Hyperledger Fabric networks: one network per Region, member slots, one  *)
(* proposal and one invitation slot at a time, a 50 percent threshold with *)
(* either comparator. Time is abstracted into expiry steps. Home gets every *)
(* action; the peer Region only creates and deletes its network, which is  *)
(* enough to check that no Home action changes it.                         *)
EXTENDS Naturals, FiniteSets
CONSTANTS Regions, Home
VARIABLES net, cmp, mem, prop, kind, target, voters, voted, yes, inv, granted, op, at, permit, prior
st == <<net,cmp,mem,prop,kind,target,voters,voted,yes,inv,granted>>
vars == <<net,cmp,mem,prop,kind,target,voters,voted,yes,inv,granted,op,at,permit,prior>>
Slots == {1,2,3}
Editions == {"starter","standard"}
Props == {"none","open","approved","rejected","expired","failed"}
Invs == {"none","pending","accepted","rejected","expired"}
MemLimit(e) == IF e="starter" THEN 2 ELSE 3
Threshold == 50
Passes(c,y,n) == IF c="gt" THEN y*100 > Threshold*n ELSE y*100 >= Threshold*n
Other(r) == CHOOSE s \in Regions : s # r

Init == /\ net=[r \in Regions |-> "none"] /\ cmp=[r \in Regions |-> "gt"]
        /\ mem=[r \in Regions |-> {}] /\ prop=[r \in Regions |-> "none"]
        /\ kind=[r \in Regions |-> "invite"] /\ target=[r \in Regions |-> 1]
        /\ voters=[r \in Regions |-> {}] /\ voted=[r \in Regions |-> {}]
        /\ yes=[r \in Regions |-> {}] /\ inv=[r \in Regions |-> "none"]
        /\ granted=[r \in Regions |-> FALSE]
        /\ op="none" /\ at=(CHOOSE r \in Regions : TRUE) /\ permit=FALSE /\ prior=st

Begin(r,k,p) == /\ op'=k /\ at'=r /\ permit'=p /\ prior'=st

CreateNetwork(r,e,c) ==
  /\ net[r]="none" /\ Begin(r,"createNetwork",TRUE)
  /\ net'=[net EXCEPT ![r]=e] /\ cmp'=[cmp EXCEPT ![r]=c] /\ mem'=[mem EXCEPT ![r]={1}]
  /\ UNCHANGED <<prop,kind,target,voters,voted,yes,inv,granted>>

(* One open proposal and one invitation slot at a time in this model.      *)
CreateProposal(r,auth,k,t) ==
  LET ok == auth /\ (k="remove" => t \in mem[r])
  IN /\ net[r] # "none" /\ prop[r] # "open"
     /\ Begin(r,"createProposal",auth /\ (k="remove" => t \in mem[r]))
     /\ prop'=[prop EXCEPT ![r]=IF ok THEN "open" ELSE prop[r]]
     /\ kind'=[kind EXCEPT ![r]=IF ok THEN k ELSE kind[r]]
     /\ target'=[target EXCEPT ![r]=IF ok THEN t ELSE target[r]]
     /\ voters'=[voters EXCEPT ![r]=IF ok THEN mem[r] ELSE voters[r]]
     /\ voted'=[voted EXCEPT ![r]=IF ok THEN {} ELSE voted[r]]
     /\ yes'=[yes EXCEPT ![r]=IF ok THEN {} ELSE yes[r]]
     /\ UNCHANGED <<net,cmp,mem,inv,granted>>

(* The outcome after a vote; written out apart from Passes so that the     *)
(* invariant checks the action against the documented rule.               *)
Outcome(c,y,no,n) ==
  IF (c="gt" /\ y*100 > Threshold*n) \/ (c="ge" /\ y*100 >= Threshold*n) THEN "approved"
  ELSE IF (c="gt" /\ ~((n-no)*100 > Threshold*n)) \/ (c="ge" /\ ~((n-no)*100 >= Threshold*n)) THEN "rejected"
  ELSE "open"

Vote(r,s,v,auth) ==
  LET valid == s \in mem[r] /\ s \in voters[r] /\ s \notin voted[r]
      ok == auth /\ valid
      vd == voted[r] \cup {s}
      ys == IF v THEN yes[r] \cup {s} ELSE yes[r]
      out == Outcome(cmp[r], Cardinality(ys), Cardinality(vd \ ys), Cardinality(voters[r]))
      removable == target[r] \in mem[r] /\ Cardinality(mem[r]) > 1
  IN /\ prop[r]="open"
     /\ Begin(r,"vote",auth /\ s \in mem[r] /\ s \in voters[r] /\ s \notin voted[r])
     /\ voted'=[voted EXCEPT ![r]=IF ok THEN vd ELSE voted[r]]
     /\ yes'=[yes EXCEPT ![r]=IF ok THEN ys ELSE yes[r]]
     /\ prop'=[prop EXCEPT ![r]=IF ~ok THEN prop[r]
                                ELSE IF out="approved" /\ kind[r]="remove" /\ ~removable THEN "failed"
                                ELSE out]
     /\ inv'=[inv EXCEPT ![r]=IF ok /\ out="approved" /\ kind[r]="invite" THEN "pending" ELSE inv[r]]
     /\ granted'=[granted EXCEPT ![r]=IF ok /\ out="approved" /\ kind[r]="invite" THEN TRUE ELSE granted[r]]
     /\ mem'=[mem EXCEPT ![r]=IF ok /\ out="approved" /\ kind[r]="remove" /\ removable
                              THEN mem[r] \ {target[r]} ELSE mem[r]]
     /\ UNCHANGED <<net,cmp,kind,target,voters>>

ExpireProposal(r) == /\ prop[r]="open" /\ Begin(r,"expire",TRUE)
                     /\ prop'=[prop EXCEPT ![r]="expired"]
                     /\ UNCHANGED <<net,cmp,mem,kind,target,voters,voted,yes,inv,granted>>

ExpireInvitation(r) == /\ inv[r]="pending" /\ Begin(r,"expire",TRUE)
                       /\ inv'=[inv EXCEPT ![r]="expired"] /\ granted'=[granted EXCEPT ![r]=FALSE]
                       /\ UNCHANGED <<net,cmp,mem,prop,kind,target,voters,voted,yes>>

CreateMember(r,auth) ==
  LET valid == Cardinality(mem[r]) < MemLimit(net[r])
      ok == auth /\ valid
      slot == CHOOSE s \in Slots : s \notin mem[r]
  IN /\ inv[r]="pending" /\ mem[r] # Slots
     /\ Begin(r,"createMember",auth /\ Cardinality(mem[r]) < MemLimit(net[r]))
     /\ mem'=[mem EXCEPT ![r]=IF ok THEN mem[r] \cup {slot} ELSE mem[r]]
     /\ inv'=[inv EXCEPT ![r]=IF ok THEN "accepted" ELSE inv[r]]
     /\ granted'=[granted EXCEPT ![r]=IF ok THEN FALSE ELSE granted[r]]
     /\ UNCHANGED <<net,cmp,prop,kind,target,voters,voted,yes>>

RejectInvitation(r,auth) ==
  /\ inv[r]="pending" /\ Begin(r,"rejectInvitation",auth)
  /\ inv'=[inv EXCEPT ![r]=IF auth THEN "rejected" ELSE inv[r]]
  /\ granted'=[granted EXCEPT ![r]=IF auth THEN FALSE ELSE granted[r]]
  /\ UNCHANGED <<net,cmp,mem,prop,kind,target,voters,voted,yes>>

(* Deleting the last member deletes the network with its proposal and     *)
(* invitation.                                                            *)
DeleteMember(r,s,auth) ==
  LET last == mem[r] = {s}
  IN /\ s \in mem[r] /\ Begin(r,"deleteMember",auth)
     /\ mem'=[mem EXCEPT ![r]=IF auth THEN mem[r] \ {s} ELSE mem[r]]
     /\ net'=[net EXCEPT ![r]=IF auth /\ last THEN "none" ELSE net[r]]
     /\ prop'=[prop EXCEPT ![r]=IF auth /\ last THEN "none" ELSE prop[r]]
     /\ inv'=[inv EXCEPT ![r]=IF auth /\ last THEN "none" ELSE inv[r]]
     /\ granted'=[granted EXCEPT ![r]=IF auth /\ last THEN FALSE ELSE granted[r]]
     /\ voters'=[voters EXCEPT ![r]=IF auth /\ last THEN {} ELSE voters[r]]
     /\ voted'=[voted EXCEPT ![r]=IF auth /\ last THEN {} ELSE voted[r]]
     /\ yes'=[yes EXCEPT ![r]=IF auth /\ last THEN {} ELSE yes[r]]
     /\ UNCHANGED <<cmp,kind,target>>

Next == \/ LET r == Home IN
             \/ \E e \in Editions, c \in {"gt","ge"} : CreateNetwork(r,e,c)
             \/ \E a \in BOOLEAN, k \in {"invite","remove"}, t \in Slots :
                  (k="invite" => t=1) /\ CreateProposal(r,a,k,t)
             \/ \E s \in Slots, v, a \in BOOLEAN : Vote(r,s,v,a)
             \/ ExpireProposal(r) \/ ExpireInvitation(r)
             \/ \E a \in BOOLEAN : CreateMember(r,a) \/ RejectInvitation(r,a)
             \/ \E s \in Slots, a \in BOOLEAN : DeleteMember(r,s,a)
        \/ \E r \in Regions \ {Home} : CreateNetwork(r,"starter","gt") \/ DeleteMember(r,1,TRUE)

TypeOK == /\ net \in [Regions -> Editions \cup {"none"}] /\ cmp \in [Regions -> {"gt","ge"}]
          /\ mem \in [Regions -> SUBSET Slots] /\ prop \in [Regions -> Props]
          /\ inv \in [Regions -> Invs] /\ permit \in BOOLEAN /\ at \in Regions
MemberLimit == \A r \in Regions : net[r] # "none" => Cardinality(mem[r]) <= MemLimit(net[r])
NetworkHasMember == \A r \in Regions : net[r] # "none" => mem[r] # {}
NoOrphans == \A r \in Regions : net[r] = "none" => (mem[r] = {} /\ prop[r] = "none" /\ inv[r] = "none")
VotersAreSnapshot == \A r \in Regions : yes[r] \subseteq voted[r] /\ voted[r] \subseteq voters[r]
DecisionFollowsPolicy ==
  \A r \in Regions :
    LET n == Cardinality(voters[r]) y == Cardinality(yes[r]) no == Cardinality(voted[r] \ yes[r])
    IN /\ prop[r] \in {"approved","failed"} => Passes(cmp[r], y, n)
       /\ prop[r] = "rejected" => (~Passes(cmp[r], y, n) /\ ~Passes(cmp[r], n-no, n))
       /\ prop[r] = "open" => (~Passes(cmp[r], y, n) /\ Passes(cmp[r], n-no, n))
(* granted records that an invitation proposal was approved and its       *)
(* invitation not yet used, rejected or expired.                          *)
InvitationNeedsApproval == \A r \in Regions : inv[r] = "pending" => granted[r]
FailedWriteFrame == (op # "none" /\ ~permit) => st = prior
PeerFrame == op # "none" =>
  LET o == Other(at) IN
    /\ net[o] = prior[1][o] /\ cmp[o] = prior[2][o] /\ mem[o] = prior[3][o] /\ prop[o] = prior[4][o]
    /\ voted[o] = prior[8][o] /\ inv[o] = prior[10][o]
=============================================================================
