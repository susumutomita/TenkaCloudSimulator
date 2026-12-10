---------------------- MODULE TransferServerPrincipals ----------------------
EXTENDS Naturals, FiniteSets
VARIABLES provider, live, users, keys, count, groups, prior, last
vars == <<provider,live,users,keys,count,groups,prior,last>>
Regions == {"east","tokyo"}
Names == {"n1","n2"}
Keys == {"k1","k2"}
Groups == {"g1","g2"}
MaxUsers == 1
MaxKeys == 1
MaxGroups == 1
Other(r) == CHOOSE x \in Regions : x # r
NoKeys == [n \in Names |-> {}]
State == [live |-> live, users |-> users, keys |-> keys, count |-> count, groups |-> groups]
Init == /\ provider \in [Regions -> {"managed","directory"}]
        /\ live = [r \in Regions |-> TRUE] /\ users = [r \in Regions |-> {}]
        /\ keys = [r \in Regions |-> NoKeys] /\ count = [r \in Regions |-> 0]
        /\ groups = [r \in Regions |-> {}]
        /\ prior = [live |-> live, users |-> users, keys |-> keys, count |-> count, groups |-> groups]
        /\ last = [op |-> "none", r |-> "east", n |-> "none", denied |-> FALSE]
Record(op,r,n,denied) == /\ prior' = State
                         /\ last' = [op |-> op, r |-> r, n |-> n, denied |-> denied]

CreateUser(r,n,allow,pass) ==
  LET ok == allow /\ pass /\ live[r] /\ provider[r]="managed" /\ n \notin users[r] /\ Cardinality(users[r] \cup {n}) <= MaxUsers
  IN /\ Record("CreateUser",r,n,~allow \/ ~pass)
     /\ users' = IF ok THEN [users EXCEPT ![r] = @ \cup {n}] ELSE users
     /\ keys' = IF ok THEN [keys EXCEPT ![r][n] = {}] ELSE keys
     /\ count' = IF ok THEN [count EXCEPT ![r] = Cardinality(users[r] \cup {n})] ELSE count
     /\ UNCHANGED <<provider,live,groups>>

DeleteUser(r,n,allow) ==
  LET ok == allow /\ live[r] /\ n \in users[r]
  IN /\ Record("DeleteUser",r,n,~allow)
     /\ users' = IF ok THEN [users EXCEPT ![r] = @ \ {n}] ELSE users
     /\ keys' = IF ok THEN [keys EXCEPT ![r][n] = {}] ELSE keys
     /\ count' = IF ok THEN [count EXCEPT ![r] = Cardinality(users[r] \ {n})] ELSE count
     /\ UNCHANGED <<provider,live,groups>>

ImportKey(r,n,k,allow) ==
  LET ok == allow /\ live[r] /\ n \in users[r] /\ Cardinality(keys[r][n]) < MaxKeys
  IN /\ Record("ImportKey",r,n,~allow)
     /\ keys' = IF ok THEN [keys EXCEPT ![r][n] = @ \cup {k}] ELSE keys
     /\ UNCHANGED <<provider,live,users,count,groups>>

DeleteKey(r,n,k,allow) ==
  LET ok == allow /\ live[r] /\ n \in users[r] /\ k \in keys[r][n]
  IN /\ Record("DeleteKey",r,n,~allow)
     /\ keys' = IF ok THEN [keys EXCEPT ![r][n] = @ \ {k}] ELSE keys
     /\ UNCHANGED <<provider,live,users,count,groups>>

CreateAccess(r,g,allow,pass) ==
  LET ok == allow /\ pass /\ live[r] /\ provider[r]="directory" /\ g \notin groups[r] /\ Cardinality(groups[r]) < MaxGroups
  IN /\ Record("CreateAccess",r,g,~allow \/ ~pass)
     /\ groups' = IF ok THEN [groups EXCEPT ![r] = @ \cup {g}] ELSE groups
     /\ UNCHANGED <<provider,live,users,keys,count>>

DeleteAccess(r,g,allow) ==
  LET ok == allow /\ live[r] /\ g \in groups[r]
  IN /\ Record("DeleteAccess",r,g,~allow)
     /\ groups' = IF ok THEN [groups EXCEPT ![r] = @ \ {g}] ELSE groups
     /\ UNCHANGED <<provider,live,users,keys,count>>

DeleteServer(r,allow) ==
  LET ok == allow /\ live[r]
  IN /\ Record("DeleteServer",r,"none",~allow)
     /\ live' = IF ok THEN [live EXCEPT ![r] = FALSE] ELSE live
     /\ users' = IF ok THEN [users EXCEPT ![r] = {}] ELSE users
     /\ keys' = IF ok THEN [keys EXCEPT ![r] = NoKeys] ELSE keys
     /\ count' = IF ok THEN [count EXCEPT ![r] = 0] ELSE count
     /\ groups' = IF ok THEN [groups EXCEPT ![r] = {}] ELSE groups
     /\ UNCHANGED provider

Next == \E r \in Regions, a,p \in BOOLEAN :
          \/ \E n \in Names : CreateUser(r,n,a,p) \/ DeleteUser(r,n,a)
                \/ \E k \in Keys : ImportKey(r,n,k,a) \/ DeleteKey(r,n,k,a)
          \/ \E g \in Groups : CreateAccess(r,g,a,p) \/ DeleteAccess(r,g,a)
          \/ DeleteServer(r,a)

NoOrphans == \A r \in Regions : ~live[r] => (users[r] = {} /\ groups[r] = {})
RegionFrame == LET o == Other(last.r)
               IN /\ live[o] = prior.live[o] /\ users[o] = prior.users[o] /\ keys[o] = prior.keys[o]
                  /\ count[o] = prior.count[o] /\ groups[o] = prior.groups[o]
DeniedFrame == last.denied => State = prior
CountMatches == \A r \in Regions : count[r] = Cardinality(users[r])
KeysBelongToUsers == \A r \in Regions, n \in Names : n \notin users[r] => keys[r][n] = {}
ProviderMatch == \A r \in Regions : /\ users[r] # {} => provider[r] = "managed"
                                    /\ groups[r] # {} => provider[r] = "directory"
Quotas == \A r \in Regions : /\ Cardinality(users[r]) <= MaxUsers /\ Cardinality(groups[r]) <= MaxGroups
                             /\ \A n \in Names : Cardinality(keys[r][n]) <= MaxKeys
KeysSurviveCreate == (last.op = "CreateUser" /\ last.n \in prior.users[last.r]) => keys = prior.keys
=============================================================================
