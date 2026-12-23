------------------------- MODULE AppFabricResources -------------------------
EXTENDS Naturals
CONSTANT Cap
VARIABLES bundle, auth, status, ing, dest, secrets, orphaned
vars == <<bundle,auth,status,ing,dest,secrets,orphaned>>
Tenants == {"t1","t2"}
Ids == {"a1","a2"}
\* The tenants the operator file declares; no other one can be connected.
Declared == {"t1"}
\* The implementation checks the credential against the authorization type and discards it.
Persist == FALSE
Init == /\ bundle=FALSE /\ auth=[a \in Ids |-> "none"] /\ status=[a \in Ids |-> "none"]
        /\ ing=[t \in Tenants |-> "none"] /\ dest=[t \in Tenants |-> 0]
        /\ secrets={} /\ orphaned=FALSE
Remember == IF Persist THEN secrets \cup {"credential"} ELSE secrets
\* An ingestion of the tenant exists although an authorization of it existed and none is left.
Dangling(old,new) == \E x \in Tenants : ing[x]#"none" /\ (\E a \in Ids : old[a]=x) /\ ~(\E a \in Ids : new[a]=x)

CreateBundle == /\ ~bundle /\ bundle'=TRUE
                /\ UNCHANGED <<auth,status,ing,dest,secrets,orphaned>>
DeleteBundle == /\ bundle /\ \A t \in Tenants : ing[t]="none"
                /\ \A a \in Ids : auth[a]="none"
                /\ bundle'=FALSE
                /\ UNCHANGED <<auth,status,ing,dest,secrets,orphaned>>
CreateAuth(a,t) == /\ bundle /\ auth[a]="none" /\ auth'=[auth EXCEPT ![a]=t]
                   /\ status'=[status EXCEPT ![a]="PendingConnect"] /\ secrets'=Remember
                   /\ UNCHANGED <<bundle,ing,dest,orphaned>>
UpdateAuth(a,t) == /\ auth[a]#"none" /\ (t=auth[a] \/ ing[auth[a]]="none")
                   /\ auth'=[auth EXCEPT ![a]=t]
                   /\ status'=[status EXCEPT ![a]="PendingConnect"] /\ secrets'=Remember
                   /\ orphaned'=(orphaned \/ Dangling(auth,[auth EXCEPT ![a]=t]))
                   /\ UNCHANGED <<bundle,ing,dest>>
DeleteAuth(a) == /\ auth[a]#"none" /\ ing[auth[a]]="none"
                 /\ auth'=[auth EXCEPT ![a]="none"] /\ status'=[status EXCEPT ![a]="none"]
                 /\ orphaned'=(orphaned \/ Dangling(auth,[auth EXCEPT ![a]="none"]))
                 /\ UNCHANGED <<bundle,ing,dest,secrets>>
Connect(a) == /\ auth[a] \in Declared /\ status'=[status EXCEPT ![a]="Connected"]
              /\ UNCHANGED <<bundle,auth,ing,dest,secrets,orphaned>>
Start(t) == /\ ing[t]#"none" /\ (\E a \in Ids : auth[a]=t /\ status[a]="Connected")
            /\ ing'=[ing EXCEPT ![t]="enabled"]
            /\ UNCHANGED <<bundle,auth,status,dest,secrets,orphaned>>
Stop(t) == /\ ing[t]="enabled" /\ ing'=[ing EXCEPT ![t]="disabled"]
           /\ UNCHANGED <<bundle,auth,status,dest,secrets,orphaned>>
CreateIngestion(t) == /\ bundle /\ ing[t]="none" /\ ing'=[ing EXCEPT ![t]="disabled"]
                      /\ UNCHANGED <<bundle,auth,status,dest,secrets,orphaned>>
DeleteIngestion(t) == /\ ing[t]="disabled" /\ dest[t]=0 /\ ing'=[ing EXCEPT ![t]="none"]
                      /\ UNCHANGED <<bundle,auth,status,dest,secrets,orphaned>>
CreateDestination(t) == /\ ing[t]#"none" /\ dest[t]<Cap /\ dest'=[dest EXCEPT ![t]=dest[t]+1]
                        /\ UNCHANGED <<bundle,auth,status,ing,secrets,orphaned>>
DeleteDestination(t) == /\ dest[t]>0 /\ dest'=[dest EXCEPT ![t]=dest[t]-1]
                        /\ UNCHANGED <<bundle,auth,status,ing,secrets,orphaned>>
Next == CreateBundle \/ DeleteBundle
        \/ (\E a \in Ids, t \in Tenants : CreateAuth(a,t) \/ UpdateAuth(a,t))
        \/ (\E a \in Ids : DeleteAuth(a) \/ Connect(a))
        \/ (\E t \in Tenants : Start(t) \/ Stop(t) \/ CreateIngestion(t) \/ DeleteIngestion(t)
              \/ CreateDestination(t) \/ DeleteDestination(t))
        \/ UNCHANGED vars

TypeOK == /\ bundle \in BOOLEAN /\ orphaned \in BOOLEAN
          /\ \A a \in Ids : auth[a] \in Tenants \cup {"none"}
          /\ \A a \in Ids : status[a] \in {"none","PendingConnect","Connected"}
          /\ \A t \in Tenants : ing[t] \in {"none","disabled","enabled"}
          /\ \A t \in Tenants : dest[t] \in Nat
          /\ secrets \subseteq {"credential"}
ParentsExist == ((\E a \in Ids : auth[a]#"none") \/ (\E t \in Tenants : ing[t]#"none")) => bundle
DestinationsHaveIngestion == \A t \in Tenants : dest[t]>0 => ing[t]#"none"
NoDanglingAuthorizationDelete == ~orphaned
\* Both hold for every tenant the operator did not declare, and so for all of
\* them when the simulator runs without the operator file.
AuthorizationNeverConnected == \A a \in Ids : auth[a] \notin Declared => status[a] \in {"none","PendingConnect"}
IngestionStaysDisabled == \A t \in Tenants : t \notin Declared => ing[t] \in {"none","disabled"}
EnabledOnlyWithAuthorization == \A t \in Tenants : ing[t]="enabled" => t \in Declared /\ \E a \in Ids : auth[a]=t
DestinationQuota == \A t \in Tenants : dest[t] =< Cap
CredentialsNotStored == secrets={}
=============================================================================
