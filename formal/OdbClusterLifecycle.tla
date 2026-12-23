------------------------- MODULE OdbClusterLifecycle -------------------------
\* Oracle Database@AWS networks, Exadata infrastructures and VM clusters in one
\* team store. Nothing is provisioned in OCI, so every resource is FAILED. A
\* cluster needs a live infrastructure and network in the same Availability
\* Zone and a host name unused in that network; a client token replays its
\* first cluster; a network or infrastructure in use cannot be deleted. last
\* records the most recent request's authorization and whether it changed state.
EXTENDS Naturals, FiniteSets
CONSTANTS Networks, Infras, Clusters, Hosts, Tokens, Limit
\* One network shares the infrastructures' zone and the others do not.
NearNet == CHOOSE x \in Networks : TRUE
NetZone == [n \in Networks |-> IF n = NearNet THEN "za" ELSE "zb"]
InfraZone == [i \in Infras |-> "za"]
None == "none"
NoToken == "notoken"
VARIABLES liveN, liveI, cl, status, last
vars == <<liveN, liveI, cl, status, last>>

Free == [infra |-> None, net |-> None, host |-> None, tok |-> NoToken]
Init == /\ liveN = {} /\ liveI = {} /\ cl = [c \in Clusters |-> Free]
        /\ status = [c \in Clusters |-> None]
        /\ last = [allowed |-> TRUE, changed |-> FALSE]

Live == {c \in Clusters : cl[c].infra # None}
HostTaken(n, h) == \E c \in Live : cl[c].net = n /\ cl[c].host = h
TokenOwner(t) == {c \in Live : cl[c].tok = t}

Record(allowed, changedNow) == last' = [allowed |-> allowed, changed |-> changedNow]

CreateNetwork(n, allowed) ==
  LET ok == allowed /\ n \notin liveN
  IN /\ liveN' = (IF ok THEN liveN \cup {n} ELSE liveN) /\ UNCHANGED <<liveI, cl, status>> /\ Record(allowed, ok)

CreateInfra(i, allowed) ==
  LET ok == allowed /\ i \notin liveI
  IN /\ liveI' = (IF ok THEN liveI \cup {i} ELSE liveI) /\ UNCHANGED <<liveN, cl, status>> /\ Record(allowed, ok)

\* A cluster is stored FAILED; a token already used replays and stores nothing.
CreateCluster(c, i, n, h, t, allowed) ==
  LET replay == t # NoToken /\ TokenOwner(t) # {}
      ok == allowed /\ ~replay /\ cl[c].infra = None /\ i \in liveI /\ n \in liveN
            /\ NetZone[n] = InfraZone[i] /\ ~HostTaken(n, h) /\ Cardinality(Live) < Limit
  IN /\ cl' = IF ok THEN [cl EXCEPT ![c] = [infra |-> i, net |-> n, host |-> h, tok |-> t]] ELSE cl
     /\ status' = IF ok THEN [status EXCEPT ![c] = "FAILED"] ELSE status
     /\ UNCHANGED <<liveN, liveI>> /\ Record(allowed, ok)

DeleteCluster(c, allowed) ==
  LET ok == allowed /\ cl[c].infra # None
  IN /\ cl' = IF ok THEN [cl EXCEPT ![c] = Free] ELSE cl
     /\ status' = IF ok THEN [status EXCEPT ![c] = None] ELSE status
     /\ UNCHANGED <<liveN, liveI>> /\ Record(allowed, ok)

DeleteNetwork(n, allowed) ==
  LET ok == allowed /\ n \in liveN /\ ~(\E c \in Live : cl[c].net = n)
  IN /\ liveN' = (IF ok THEN liveN \ {n} ELSE liveN) /\ UNCHANGED <<liveI, cl, status>> /\ Record(allowed, ok)

DeleteInfra(i, allowed) ==
  LET ok == allowed /\ i \in liveI /\ ~(\E c \in Live : cl[c].infra = i)
  IN /\ liveI' = (IF ok THEN liveI \ {i} ELSE liveI) /\ UNCHANGED <<liveN, cl, status>> /\ Record(allowed, ok)

Next == \E a \in BOOLEAN :
          \/ \E n \in Networks : CreateNetwork(n, a) \/ DeleteNetwork(n, a)
          \/ \E i \in Infras : CreateInfra(i, a) \/ DeleteInfra(i, a)
          \/ \E c \in Clusters, i \in Infras, n \in Networks, h \in Hosts, t \in Tokens \cup {NoToken} : CreateCluster(c, i, n, h, t, a)
          \/ \E c \in Clusters : DeleteCluster(c, a)

TypeOK == /\ liveN \subseteq Networks /\ liveI \subseteq Infras
          /\ status \in [Clusters -> STRING]
ClustersHaveLiveParents == \A c \in Live : cl[c].infra \in liveI /\ cl[c].net \in liveN
NeverProvisioned == \A c \in Clusters : (c \in Live) <=> (status[c] = "FAILED")
SameZone == \A c \in Live : NetZone[cl[c].net] = InfraZone[cl[c].infra]
HostUnique == \A c, d \in Live : c # d /\ cl[c].net = cl[d].net => cl[c].host # cl[d].host
TokenOnce == \A t \in Tokens : Cardinality(TokenOwner(t)) <= 1
ClusterLimit == Cardinality(Live) <= Limit
DeniedChangesNothing == ~last.allowed => ~last.changed
=============================================================================
