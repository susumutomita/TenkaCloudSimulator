---------------------------- MODULE EVSEnvironments ----------------------------
(* Amazon Elastic VMware Service environments with a VCF version, in
   internal/aws/catalog/evs.go (EVSSelfDeployed.tla has the other ones):
   a create stores a request, never a deployment, under a Region quota and
   Region-unique host names; refused creates and deletes change nothing;
   authorization comes before existence is disclosed; reads and the host list
   answer from the request's Region only; elapsed time never moves an
   environment past CREATING; delete frees the environment's host name.
   permit is the decision the specification asks for and ok the one the
   implementation applies; mutants change ok or the shared rules. *)
EXTENDS Naturals, FiniteSets
CONSTANTS Regions, Ids, Hosts, Quota, MaxTime
VARIABLES region, hostOf, clock, op, permit, changed, shown, target
vars == <<region, hostOf, clock, op, permit, changed, shown, target>>
None == "none"
Live(r) == {i \in Ids : region[i] = r}
Owner(r, h) == {i \in Live(r) : hostOf[i] = h}

Init == /\ region = [i \in Ids |-> None] /\ hostOf = [i \in Ids |-> None]
        /\ clock = 0 /\ op = "none" /\ permit = FALSE /\ changed = FALSE /\ shown = "none"
        /\ target = <<None, None>>

\* CreateEnvironment: evs:CreateEnvironment, evs:TagResource when tagged, the
\* input rules, a durable commit, the Region quota and a free host name.
Create(r, i, h, allow, tagged, tagAllow, valid, durable) ==
  LET authorized == allow /\ (~tagged \/ tagAllow)
      fresh == region[i] = None
      underQuota == Cardinality(Live(r)) < Quota
      hostFree == Owner(r, h) = {}
      guard == authorized /\ valid /\ durable /\ fresh /\ underQuota /\ hostFree
      ok == allow /\ (~tagged \/ tagAllow) /\ valid /\ durable /\ fresh /\ underQuota /\ hostFree
  IN /\ op' = "create" /\ permit' = guard
     /\ region' = IF ok THEN [region EXCEPT ![i] = r] ELSE region
     /\ hostOf' = IF ok THEN [hostOf EXCEPT ![i] = h] ELSE hostOf
     /\ changed' = (region' # region \/ hostOf' # hostOf)
     /\ shown' = "none" /\ target' = <<r, i>> /\ UNCHANGED clock

\* DeleteEnvironment removes the environment and frees its host name at once.
Delete(r, i, allow, durable) ==
  LET guard == allow /\ durable /\ region[i] = r
      done == allow /\ durable /\ region[i] = r
  IN /\ op' = "delete" /\ permit' = guard
     /\ region' = IF done THEN [region EXCEPT ![i] = None] ELSE region
     /\ hostOf' = IF done THEN [hostOf EXCEPT ![i] = None] ELSE hostOf
     /\ changed' = (region' # region \/ hostOf' # hostOf)
     /\ shown' = "none" /\ target' = <<r, i>> /\ UNCHANGED clock

\* GetEnvironment (hosts FALSE) and ListEnvironmentHosts (hosts TRUE):
\* authorize, then look the environment up in the request's Region.
Read(r, i, allow, hosts) ==
  /\ op' = IF hosts THEN "listHosts" ELSE "get"
  /\ permit' = allow
  /\ shown' = IF ~allow THEN "denied" ELSE IF region[i] # r THEN "notfound" ELSE IF hosts THEN "initializing" ELSE "CREATING"
  /\ changed' = FALSE /\ target' = <<r, i>>
  /\ UNCHANGED <<region, hostOf, clock>>

\* The engine clock advances; state is evaluated on read, so nothing else moves.
Tick == /\ clock < MaxTime /\ clock' = clock + 1 /\ op' = "tick"
        /\ permit' = TRUE /\ changed' = FALSE /\ shown' = "none"
        /\ UNCHANGED <<region, hostOf, target>>

Next == \/ \E r \in Regions, i \in Ids, h \in Hosts, a, t, ta, v, d \in BOOLEAN : Create(r, i, h, a, t, ta, v, d)
        \/ \E r \in Regions, i \in Ids, a, d \in BOOLEAN : Delete(r, i, a, d)
        \/ \E r \in Regions, i \in Ids, a, h \in BOOLEAN : Read(r, i, a, h)
        \/ Tick

TypeOK == /\ region \in [Ids -> Regions \cup {None}] /\ hostOf \in [Ids -> Hosts \cup {None}]
          /\ clock \in 0..MaxTime /\ permit \in BOOLEAN /\ changed \in BOOLEAN
\* At most Quota environments per Region.
RegionQuota == \A r \in Regions : Cardinality(Live(r)) <= Quota
\* A host name belongs to at most one live environment of a Region.
UniqueHostNames == \A r \in Regions, h \in Hosts : Cardinality(Owner(r, h)) <= 1
\* A live environment holds a host name and a deleted one holds none.
HostOwnership == \A i \in Ids : (region[i] = None) <=> (hostOf[i] = None)
\* A refused create or delete changes nothing.
RefusedFrame == (op \in {"create", "delete"} /\ ~permit) => ~changed
\* A denied caller learns nothing about existence.
AuthorizedDisclosure == (op \in {"get", "listHosts"} /\ ~permit) => shown = "denied"
\* A read answers from the request's Region only: an environment stored in
\* another Region, or nowhere, is not found.
RegionIsolation == (op \in {"get", "listHosts"} /\ permit /\ region[target[2]] # target[1]) => shown = "notfound"
\* Nothing is deployed: a read never reports a state past CREATING, and the
\* host list is always the initializing refusal.
NeverDeployed == /\ (op = "get" /\ permit) => shown \in {"CREATING", "notfound"}
                 /\ (op = "listHosts" /\ permit) => shown \in {"initializing", "notfound"}
=============================================================================
