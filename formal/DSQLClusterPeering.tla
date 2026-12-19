------------------------- MODULE DSQLClusterPeering -------------------------
EXTENDS Naturals
CONSTANT MaxVersion
VARIABLES c, policy, prior, ok, stale, seen
vars == <<c,policy,prior,ok,stale,seen>>
Ids == {"a","b"}
Other(k) == IF k="a" THEN "b" ELSE "a"
Witnesses == {"w1","w2"}
Statuses == {"absent","PENDING_SETUP","CREATING","ACTIVE","UPDATING","PENDING_DELETE","DELETING","gone"}
Peered == {"CREATING","ACTIVE","UPDATING","PENDING_DELETE"}
Leaving == {"PENDING_DELETE","DELETING","gone"}
Blank == [status |-> "absent", protected |-> FALSE, witness |-> "w1", names |-> FALSE]
NoPolicy == [present |-> FALSE, version |-> 0]

Init == /\ c=[k \in Ids |-> Blank] /\ policy=NoPolicy /\ prior=[c |-> c, policy |-> policy]
        /\ ok=TRUE /\ stale=FALSE /\ seen=0

\* A request is applied only when IAM permits it and its own rules hold.
Apply(permit,valid) == permit /\ valid
Request(accepted,nextC,nextPolicy,isStale) ==
  /\ prior'=[c |-> c, policy |-> policy] /\ ok'=accepted /\ stale'=isStale
  /\ c'=nextC /\ policy'=nextPolicy
  /\ seen'=IF nextPolicy.version > seen THEN nextPolicy.version ELSE seen

\* CreateCluster with a witness; it may name a peer that waits and names nobody.
Create(k,w,name,protect,permit) ==
  LET peer == c[Other(k)]
      valid == c[k].status="absent" /\ (name => (peer.status="PENDING_SETUP" /\ peer.witness=w /\ ~peer.names))
      made == [status |-> "PENDING_SETUP", protected |-> protect, witness |-> w, names |-> name]
  IN Request(permit /\ valid, IF Apply(permit,valid) THEN [c EXCEPT ![k]=made] ELSE c, policy, FALSE)

\* UpdateCluster naming the peer: both clusters start once each names the other.
Name(k,permit) ==
  LET o == Other(k)
      sameWitness == c[o].witness=c[k].witness
      valid == c[k].status="PENDING_SETUP" /\ c[o].status="PENDING_SETUP" /\ sameWitness
      mutual == c[o].names
      next == IF mutual THEN [c EXCEPT ![k].names=TRUE, ![k].status="CREATING", ![o].status="CREATING"]
                        ELSE [c EXCEPT ![k].names=TRUE]
  IN Request(permit /\ valid, IF Apply(permit,valid) THEN next ELSE c, policy, FALSE)

Unname(k,permit) ==
  LET waiting == c[k].status="PENDING_SETUP"
      valid == waiting /\ c[k].names
  IN Request(permit /\ valid, IF Apply(permit,valid) THEN [c EXCEPT ![k].names=FALSE] ELSE c, policy, FALSE)

\* UpdateCluster with another witness: only before peering, and a named peer must share it.
Rewitness(k,w,permit) ==
  LET o == Other(k)
      settable == c[k].status="PENDING_SETUP"
      agrees == c[k].names => (c[o].status="PENDING_SETUP" /\ c[o].witness=w)
      valid == settable /\ agrees
  IN Request(permit /\ valid, IF Apply(permit,valid) THEN [c EXCEPT ![k].witness=w] ELSE c, policy, FALSE)

Protect(k,v,permit) ==
  LET valid == c[k].status \in {"ACTIVE","PENDING_SETUP"}
      next == [c EXCEPT ![k].protected=v, ![k].status=IF c[k].status="ACTIVE" THEN "UPDATING" ELSE "PENDING_SETUP"]
  IN Request(permit /\ valid, IF Apply(permit,valid) THEN next ELSE c, policy, FALSE)

\* DeleteCluster: a peered cluster waits for its peer; a repeated delete changes nothing.
Delete(k,permit) ==
  LET s == c[k].status
      unprotected == ~c[k].protected
      valid == s \in {"PENDING_SETUP","ACTIVE","PENDING_DELETE","DELETING"} /\ (s \in {"PENDING_SETUP","ACTIVE"} => unprotected)
      next == CASE s="PENDING_SETUP" -> [c EXCEPT ![k].status="DELETING"]
                [] s="ACTIVE" -> [c EXCEPT ![k].status="PENDING_DELETE"]
                [] OTHER -> c
  IN Request(permit /\ valid, IF Apply(permit,valid) THEN next ELSE c, policy, FALSE)

\* The resource policy of cluster a. Expectation 0 stands for no expectedPolicyVersion.
Exists == c["a"].status \notin {"absent","gone"}
Put(expected,permit) ==
  LET isStale == expected # 0 /\ (~policy.present \/ expected # policy.version)
      current == ~isStale
      valid == Exists /\ current /\ policy.version < MaxVersion
      next == [present |-> TRUE, version |-> policy.version+1]
  IN Request(permit /\ valid, c, IF Apply(permit,valid) THEN next ELSE policy, isStale)
Drop(expected,permit) ==
  LET isStale == expected # 0 /\ policy.present /\ expected # policy.version
      matching == ~isStale
      valid == Exists /\ policy.present /\ matching
      next == [policy EXCEPT !.present=FALSE]
  IN Request(permit /\ valid, c, IF Apply(permit,valid) THEN next ELSE policy, isStale)

\* Steps of the engine clock are not requests. A removed cluster takes its policy along.
Clock(nextC,nextPolicy) ==
  /\ c'=nextC /\ policy'=nextPolicy /\ prior'=[c |-> nextC, policy |-> nextPolicy]
  /\ ok'=TRUE /\ stale'=FALSE /\ seen'=nextPolicy.version
Settle(k) ==
  /\ c[k].status \in {"CREATING","UPDATING","DELETING"}
  /\ Clock([c EXCEPT ![k].status=IF c[k].status="DELETING" THEN "gone" ELSE "ACTIVE"],
           IF k="a" /\ c[k].status="DELETING" THEN NoPolicy ELSE policy)
BothWait == c["a"].status="PENDING_DELETE" /\ c["b"].status="PENDING_DELETE"
Leave == /\ BothWait /\ Clock([k \in Ids |-> [c[k] EXCEPT !.status="DELETING"]], policy)

Next == \/ \E k \in Ids, w \in Witnesses, n,p,permit \in BOOLEAN : Create(k,w,n,p,permit)
        \/ \E k \in Ids, permit \in BOOLEAN : Name(k,permit) \/ Unname(k,permit) \/ Delete(k,permit)
        \/ \E k \in Ids, w \in Witnesses, permit \in BOOLEAN : Rewitness(k,w,permit)
        \/ \E k \in Ids, v,permit \in BOOLEAN : Protect(k,v,permit)
        \/ \E e \in 0..MaxVersion, permit \in BOOLEAN : Put(e,permit) \/ Drop(e,permit)
        \/ \E k \in Ids : Settle(k)
        \/ Leave

TypeOK == /\ c \in [Ids -> [status : Statuses, protected : BOOLEAN, witness : Witnesses, names : BOOLEAN]]
          /\ policy \in [present : BOOLEAN, version : 0..MaxVersion]
          /\ ok \in BOOLEAN /\ stale \in BOOLEAN /\ seen \in 0..MaxVersion
ProtectedNeverDeleted == \A k \in Ids : c[k].status \in Leaving => ~c[k].protected
MutualActive == \A k \in Ids : c[k].status="ACTIVE" =>
                  /\ c["a"].names /\ c["b"].names /\ c["a"].witness=c["b"].witness
                  /\ c[Other(k)].status \in Peered
RefusedFrame == ~ok => (c=prior.c /\ policy=prior.policy)
StaleFrame == stale => policy=prior.policy
VersionMonotonic == policy.version >= seen
PolicyNeedsCluster == ~Exists => ~policy.present
=============================================================================
