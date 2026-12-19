-------------------------- MODULE MemoryDBClusterACL --------------------------
(* Amazon MemoryDB users, ACLs and clusters of internal/aws/catalog/memorydb.go
   and memorydb_cluster.go. Region r1 runs every operation; the peer Region r2
   runs user operations, so an operation of either Region could touch the
   other. Each request carries one IAM decision, a validation outcome folded
   into its guard, and a storage outcome; a refused or failed request writes
   nothing. Time passing settles creating and modifying ACLs. *)
EXTENDS Naturals

Regions == {"r1", "r2"}
Users == {"u1"}
Default == "default"
ACLs == {"a1"}
Open == "open-access"
NONE == "none"
Clusters == {"c1", "c2"}
Limit == 3
Decisions == {"allow", "deny", "implicit"}
NoCluster == [acl |-> NONE, tls |-> TRUE, nodes |-> 0]

VARIABLES st, prior, last
vars == <<st, prior, last>>

Used(s, r) == s.cl[r]["c1"].nodes + s.cl[r]["c2"].nodes

Init == /\ st = [users |-> [r \in Regions |-> {}], acls |-> [r \in Regions |-> {}],
                 members |-> [r \in Regions |-> [a \in ACLs |-> {}]], active |-> [r \in Regions |-> {}],
                 cl |-> [r \in Regions |-> [c \in Clusters |-> NoCluster]]]
        /\ prior = st
        /\ last = [kind |-> "none", region |-> NONE, ok |-> TRUE, acl |-> NONE]

\* One request: it writes next only when allowed, valid and durable. ok is the
\* implementation's commit decision; permitted is the specified one.
Apply(r, kind, acl, valid, decision, durable, next) ==
  LET ok == decision = "allow" /\ valid /\ durable
      permitted == durable /\ valid /\ decision \notin {"deny", "implicit"} IN
  /\ prior' = st
  /\ st' = IF ok THEN next ELSE st
  /\ last' = [kind |-> kind, region |-> r, ok |-> permitted, acl |-> acl]

CreateUser(r, u, d, w) ==
  Apply(r, "createUser", NONE, u \notin st.users[r], d, w, [st EXCEPT !.users[r] = @ \cup {u}])

\* DeleteUser removes the user from every ACL of its Region.
DeleteUser(r, u, d, w) ==
  Apply(r, "deleteUser", NONE, u \in st.users[r], d, w,
        [st EXCEPT !.users[r] = @ \ {u}, !.members[r] = [a \in ACLs |-> @[a] \ {u}]])

CreateACL(r, a, S, d, w) ==
  Apply(r, "createACL", a, a \notin st.acls[r] /\ S \ {Default} \subseteq st.users[r] /\ Default \notin S, d, w,
        [st EXCEPT !.acls[r] = @ \cup {a}, !.members[r][a] = S, !.active[r] = @ \ {a}])

UpdateACL(r, a, S, d, w) ==
  Apply(r, "updateACL", a, a \in st.active[r] /\ S \ {Default} \subseteq st.users[r] /\ Default \notin S, d, w,
        [st EXCEPT !.members[r][a] = S, !.active[r] = @ \ {a}])

DeleteACL(r, a, d, w) ==
  Apply(r, "deleteACL", a, a \in st.acls[r] /\ \A c \in Clusters : st.cl[r][c].acl # a, d, w,
        [st EXCEPT !.acls[r] = @ \ {a}, !.active[r] = @ \ {a}, !.members[r][a] = {}])

Associable(r, a, tls) == (a = Open \/ a \in st.active[r]) /\ (tls \/ a = Open)

CreateCluster(r, c, a, tls, n, d, w) ==
  Apply(r, "createCluster", a, st.cl[r][c].acl = NONE /\ Associable(r, a, tls) /\ Used(st, r) + n <= Limit, d, w,
        [st EXCEPT !.cl[r][c] = [acl |-> a, tls |-> tls, nodes |-> n]])

UpdateClusterACL(r, c, a, d, w) ==
  Apply(r, "updateClusterACL", a, st.cl[r][c].acl # NONE /\ Associable(r, a, st.cl[r][c].tls), d, w,
        [st EXCEPT !.cl[r][c].acl = a])

DeleteCluster(r, c, d, w) ==
  Apply(r, "deleteCluster", NONE, st.cl[r][c].acl # NONE, d, w, [st EXCEPT !.cl[r][c] = NoCluster])

\* The engine clock passes the transition window: every ACL of r settles.
Settle(r) == /\ st' = [st EXCEPT !.active[r] = st.acls[r]] /\ prior' = st
             /\ last' = [kind |-> "settle", region |-> r, ok |-> TRUE, acl |-> NONE]

Next ==
  \E d \in Decisions, w \in BOOLEAN :
    \/ \E r \in Regions, u \in Users : CreateUser(r, u, d, w) \/ DeleteUser(r, u, d, w)
    \/ \E a \in ACLs, S \in SUBSET (Users \cup {Default}) : CreateACL("r1", a, S, d, w) \/ UpdateACL("r1", a, S, d, w)
    \/ \E a \in ACLs : DeleteACL("r1", a, d, w)
    \/ \E c \in Clusters, a \in ACLs \cup {Open}, tls \in BOOLEAN, n \in {1, 2} : CreateCluster("r1", c, a, tls, n, d, w)
    \/ \E c \in Clusters, a \in ACLs \cup {Open} : UpdateClusterACL("r1", c, a, d, w)
    \/ \E c \in Clusters : DeleteCluster("r1", c, d, w)
    \/ Settle("r1")

Spec == Init /\ [][Next]_vars

TypeOK == /\ \A r \in Regions : /\ st.users[r] \subseteq Users /\ st.acls[r] \subseteq ACLs /\ st.active[r] \subseteq st.acls[r]
                                /\ \A c \in Clusters : st.cl[r][c].nodes \in 0..2 /\ st.cl[r][c].acl \in ACLs \cup {Open, NONE}
          /\ last.ok \in BOOLEAN
\* Every member of an ACL is a user of the same Region (the default user aside).
MembersExist == \A r \in Regions, a \in ACLs : st.members[r][a] \ {Default} \subseteq st.users[r]
\* The default user belongs only to the open-access ACL.
DefaultOnlyOpenAccess == \A r \in Regions, a \in ACLs : Default \notin st.members[r][a]
\* A cluster names open-access or an ACL that exists in its Region.
ClusterACLExists == \A r \in Regions, c \in Clusters : st.cl[r][c].acl \in {NONE, Open} \cup st.acls[r]
\* A cluster without TLS uses the open-access ACL.
PlainUsesOpenAccess == \A r \in Regions, c \in Clusters : (st.cl[r][c].acl # NONE /\ ~st.cl[r][c].tls) => st.cl[r][c].acl = Open
\* Clusters of a Region hold at most the Region's node quota.
NodeQuota == \A r \in Regions : Used(st, r) <= Limit
\* A cluster is associated only with open-access or an ACL that was active.
AssociateActive == (last.ok /\ last.kind \in {"createCluster", "updateClusterACL"}) => (last.acl = Open \/ last.acl \in prior.active[last.region])
\* A refused or failed request leaves every Region as it was.
FailedWriteFrame == ~last.ok => st = prior
\* A request changes only the Region it was sent to.
RegionFrame == last.region # NONE =>
  \A r \in Regions \ {last.region} : /\ st.users[r] = prior.users[r] /\ st.acls[r] = prior.acls[r]
                                    /\ st.members[r] = prior.members[r] /\ st.cl[r] = prior.cl[r]
===============================================================================
