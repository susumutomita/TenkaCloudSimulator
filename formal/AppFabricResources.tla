------------------------- MODULE AppFabricResources -------------------------
EXTENDS Naturals
CONSTANT Cap
VARIABLES bundle, auth, ing, dest, secrets, orphaned, peer
vars == <<bundle,auth,ing,dest,secrets,orphaned,peer>>
Tenants == {"t1","t2"}
Init == /\ bundle=FALSE /\ auth=[t \in Tenants |-> "none"] /\ ing=[t \in Tenants |-> "none"]
        /\ dest=[t \in Tenants |-> 0] /\ secrets={} /\ orphaned=FALSE /\ peer=FALSE

CreateBundle == /\ ~bundle /\ bundle'=TRUE
                /\ UNCHANGED <<auth,ing,dest,secrets,orphaned,peer>>
DeleteBundle == /\ bundle /\ \A t \in Tenants : auth[t]="none" /\ ing[t]="none"
                /\ bundle'=FALSE
                /\ UNCHANGED <<auth,ing,dest,secrets,orphaned,peer>>
CreateAuth(t) == /\ bundle /\ auth[t]="none" /\ auth'=[auth EXCEPT ![t]="PendingConnect"]
                 /\ UNCHANGED <<bundle,ing,dest,secrets,orphaned,peer>>
UpdateAuth(t) == /\ auth[t]#"none" /\ auth'=[auth EXCEPT ![t]="PendingConnect"]
                 /\ UNCHANGED <<bundle,ing,dest,secrets,orphaned,peer>>
DeleteAuth(t) == /\ auth[t]#"none" /\ ing[t]="none"
                 /\ auth'=[auth EXCEPT ![t]="none"]
                 /\ orphaned'=(orphaned \/ ing[t]#"none")
                 /\ UNCHANGED <<bundle,ing,dest,secrets,peer>>
CreateIngestion(t) == /\ bundle /\ ing[t]="none" /\ ing'=[ing EXCEPT ![t]="disabled"]
                      /\ UNCHANGED <<bundle,auth,dest,secrets,orphaned,peer>>
DeleteIngestion(t) == /\ ing[t]#"none" /\ dest[t]=0 /\ ing'=[ing EXCEPT ![t]="none"]
                      /\ UNCHANGED <<bundle,auth,dest,secrets,orphaned,peer>>
CreateDestination(t) == /\ ing[t]#"none" /\ dest[t]<Cap /\ dest'=[dest EXCEPT ![t]=dest[t]+1]
                        /\ UNCHANGED <<bundle,auth,ing,secrets,orphaned,peer>>
DeleteDestination(t) == /\ dest[t]>0 /\ dest'=[dest EXCEPT ![t]=dest[t]-1]
                        /\ UNCHANGED <<bundle,auth,ing,secrets,orphaned,peer>>
Next == CreateBundle \/ DeleteBundle
        \/ (\E t \in Tenants : CreateAuth(t) \/ UpdateAuth(t) \/ DeleteAuth(t)
              \/ CreateIngestion(t) \/ DeleteIngestion(t)
              \/ CreateDestination(t) \/ DeleteDestination(t))
        \/ UNCHANGED vars

TypeOK == /\ bundle \in BOOLEAN /\ peer \in BOOLEAN /\ orphaned \in BOOLEAN
          /\ \A t \in Tenants : auth[t] \in {"none","PendingConnect","Connected"}
          /\ \A t \in Tenants : ing[t] \in {"none","disabled","enabled"}
          /\ \A t \in Tenants : dest[t] \in Nat
          /\ secrets \subseteq {"credential"}
ParentsExist == (\E t \in Tenants : auth[t]#"none" \/ ing[t]#"none") => bundle
DestinationsHaveIngestion == \A t \in Tenants : dest[t]>0 => ing[t]#"none"
NoDanglingAuthorizationDelete == ~orphaned
AuthorizationNeverConnected == \A t \in Tenants : auth[t] \in {"none","PendingConnect"}
IngestionStaysDisabled == \A t \in Tenants : ing[t] \in {"none","disabled"}
DestinationQuota == \A t \in Tenants : dest[t] =< Cap
CredentialsNotStored == secrets={}
PeerFrame == ~peer
=============================================================================
