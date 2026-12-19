------------------------ MODULE IoTCertificateAttachments ------------------------
(* AWS IoT Core certificates, policy attachments and thing principals of one
   Region. c1 belongs to this Region and c2 to a peer Region, so its ARN is
   never attached here. Every mutation is authorized first; a refused or
   invalid request changes nothing. *)
EXTENDS Naturals, FiniteSets
Certs == {"c1","c2"}
Policies == {"p1","p2"}
Things == {"t1","t2"}
Statuses == {"none","ACTIVE","INACTIVE","REVOKED"}
Decisions == {"allow","deny","implicit"}
MaxPolicies == 1  \* the documented quota is 10; one keeps the model small
Home == [c \in Certs |-> IF c = "c1" THEN "local" ELSE "peer"]

VARIABLES status, revoked, policy, thing, polAtt, thingAtt, exclusive, ok, changed, deletedBusy
vars == <<status,revoked,policy,thing,polAtt,thingAtt,exclusive,ok,changed,deletedBusy>>
state == <<status,revoked,policy,thing,polAtt,thingAtt,exclusive>>

Init == /\ status = [c \in Certs |-> IF Home[c] = "local" THEN "none" ELSE "ACTIVE"] /\ revoked = [c \in Certs |-> FALSE]
        /\ policy = [p \in Policies |-> FALSE] /\ thing = [t \in Things |-> FALSE]
        /\ polAtt = {} /\ thingAtt = {} /\ exclusive = {}
        /\ ok = TRUE /\ changed = FALSE /\ deletedBusy = FALSE

\* Granted is the identity-policy check of the implementation: only an
\* explicit allow without a deny grants the request.
Granted(d) == d = "allow"
\* Commit applies a granted, valid change; anything else leaves the state as
\* it was. ok records what the request should answer, independently of the
\* guard that decides the write.
Commit(d, valid, next) ==
  /\ ok' = (d = "allow" /\ valid)
  /\ IF Granted(d) /\ valid THEN next ELSE UNCHANGED state
  /\ changed' = (state' # state)

Local(c) == Home[c] = "local"
Bound(c) == {t \in Things : <<t,c>> \in thingAtt}

Create(c, s, d) ==
  /\ Commit(d, status[c] = "none" /\ Local(c) /\ s \in {"ACTIVE","INACTIVE"},
       /\ status' = [status EXCEPT ![c] = s]
       /\ UNCHANGED <<revoked,policy,thing,polAtt,thingAtt,exclusive>>)
  /\ deletedBusy' = FALSE

Update(c, s, d) ==
  /\ Commit(d, Local(c) /\ status[c] # "none" /\ s \in {"ACTIVE","INACTIVE","REVOKED"}
              /\ (status[c] = "REVOKED" => s = "REVOKED"),
       /\ status' = [status EXCEPT ![c] = s]
       /\ revoked' = [revoked EXCEPT ![c] = revoked[c] \/ s = "REVOKED"]
       /\ UNCHANGED <<policy,thing,polAtt,thingAtt,exclusive>>)
  /\ deletedBusy' = FALSE

DeleteCert(c, force, d) ==
  /\ Commit(d, Local(c) /\ status[c] \in {"INACTIVE","REVOKED"} /\ Bound(c) = {}
              /\ (force \/ \A p \in Policies : <<p,c>> \notin polAtt),
       /\ status' = [status EXCEPT ![c] = "none"]
       /\ revoked' = [revoked EXCEPT ![c] = FALSE]
       /\ polAtt' = {a \in polAtt : a[2] # c}
       /\ UNCHANGED <<policy,thing,thingAtt,exclusive>>)
  /\ deletedBusy' = (status'[c] = "none" /\ status[c] # "none" /\ (status[c] = "ACTIVE" \/ Bound(c) # {}))

CreatePolicy(p, d) ==
  /\ Commit(d, ~policy[p], policy' = [policy EXCEPT ![p] = TRUE]
       /\ UNCHANGED <<status,revoked,thing,polAtt,thingAtt,exclusive>>)
  /\ deletedBusy' = FALSE

DeletePolicy(p, d) ==
  /\ Commit(d, policy[p] /\ (\A c \in Certs : <<p,c>> \notin polAtt),
       policy' = [policy EXCEPT ![p] = FALSE]
       /\ UNCHANGED <<status,revoked,thing,polAtt,thingAtt,exclusive>>)
  /\ deletedBusy' = FALSE

CreateThing(t, d) ==
  /\ Commit(d, ~thing[t], thing' = [thing EXCEPT ![t] = TRUE]
       /\ UNCHANGED <<status,revoked,policy,polAtt,thingAtt,exclusive>>)
  /\ deletedBusy' = FALSE

DeleteThing(t, d) ==
  /\ Commit(d, thing[t] /\ (\A c \in Certs : <<t,c>> \notin thingAtt),
       thing' = [thing EXCEPT ![t] = FALSE]
       /\ UNCHANGED <<status,revoked,policy,polAtt,thingAtt,exclusive>>)
  /\ deletedBusy' = FALSE

AttachPolicy(p, c, d) ==
  /\ Commit(d, Local(c) /\ policy[p] /\ status[c] # "none"
              /\ (<<p,c>> \notin polAtt => Cardinality({q \in Policies : <<q,c>> \in polAtt}) < MaxPolicies),
       polAtt' = polAtt \cup {<<p,c>>}
       /\ UNCHANGED <<status,revoked,policy,thing,thingAtt,exclusive>>)
  /\ deletedBusy' = FALSE

DetachPolicy(p, c, d) ==
  /\ Commit(d, Local(c), polAtt' = polAtt \ {<<p,c>>}
       /\ UNCHANGED <<status,revoked,policy,thing,thingAtt,exclusive>>)
  /\ deletedBusy' = FALSE

AttachThing(t, c, excl, d) ==
  /\ Commit(d, Local(c) /\ thing[t] /\ status[c] # "none"
              /\ (\A u \in Things : <<u,c>> \in exclusive => u = t)
              /\ (excl => Bound(c) \subseteq {t}),
       /\ thingAtt' = thingAtt \cup {<<t,c>>}
       /\ exclusive' = IF excl THEN exclusive \cup {<<t,c>>} ELSE exclusive \ {<<t,c>>}
       /\ UNCHANGED <<status,revoked,policy,thing,polAtt>>)
  /\ deletedBusy' = FALSE

DetachThing(t, c, d) ==
  /\ Commit(d, thing[t],
       /\ thingAtt' = thingAtt \ {<<t,c>>}
       /\ exclusive' = exclusive \ {<<t,c>>}
       /\ UNCHANGED <<status,revoked,policy,thing,polAtt>>)
  /\ deletedBusy' = FALSE

Next ==
  \E d \in Decisions :
    \/ \E c \in Certs, s \in Statuses : Create(c, s, d) \/ Update(c, s, d)
    \/ \E c \in Certs, f \in BOOLEAN : DeleteCert(c, f, d)
    \/ \E p \in Policies : CreatePolicy(p, d) \/ DeletePolicy(p, d)
    \/ \E t \in Things : CreateThing(t, d) \/ DeleteThing(t, d)
    \/ \E p \in Policies, c \in Certs : AttachPolicy(p, c, d) \/ DetachPolicy(p, c, d)
    \/ \E t \in Things, c \in Certs, e \in BOOLEAN : AttachThing(t, c, e, d) \/ DetachThing(t, c, d)

TypeOK == /\ status \in [Certs -> Statuses] /\ revoked \in [Certs -> BOOLEAN]
          /\ polAtt \subseteq Policies \X Certs /\ thingAtt \subseteq Things \X Certs
          /\ exclusive \subseteq Things \X Certs /\ ok \in BOOLEAN /\ changed \in BOOLEAN
RefusedChangesNothing == ~ok => ~changed
AttachmentsAreLive == /\ \A a \in polAtt : policy[a[1]] /\ status[a[2]] # "none"
                      /\ \A a \in thingAtt : thing[a[1]] /\ status[a[2]] # "none"
RegionIsolation == \A a \in polAtt \cup thingAtt : Home[a[2]] = "local"
PolicyLimit == \A c \in Certs : Cardinality({p \in Policies : <<p,c>> \in polAtt}) <= MaxPolicies
ExclusiveThing == \A a \in exclusive : a \in thingAtt /\ Bound(a[2]) = {a[1]}
RevokedIsFinal == \A c \in Certs : revoked[c] => status[c] = "REVOKED"
NoBusyDeletion == ~deletedBusy
==================================================================================
