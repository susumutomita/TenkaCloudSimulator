------------------------- MODULE M2ApplicationVersions -------------------------
\* AWS Mainframe Modernization applications and runtime environments in two
\* Regions: an application stores every version with its definition, an update
\* refuses a stale current version, deletion removes the versions, environment
\* names are unique within the account, environments need a resolved network,
\* and the documented per-Region quota bounds both kinds.
EXTENDS Naturals, FiniteSets
CONSTANTS Regions, Apps, Envs, Names, Defs, MaxV, Quota
VARIABLES apps, latest, defs, envs, envName, prior, last
vars == <<apps, latest, defs, envs, envName, prior, last>>

None == "none"
Keep == "keep"
Versions == 1..MaxV
NoDefs == [v \in Versions |-> None]
Snapshot == [apps |-> apps, latest |-> latest, defs |-> defs, envs |-> envs, envName |-> envName]
AnyRegion == CHOOSE r \in Regions : TRUE
AnyApp == CHOOSE a \in Apps : TRUE
Op(k, r, a, allow, current, net, d) == [kind |-> k, r |-> r, a |-> a, allow |-> allow, current |-> current, net |-> net, d |-> d]
NoOp == Op("none", AnyRegion, AnyApp, TRUE, 0, TRUE, None)
LiveApps == UNION {apps[r] : r \in Regions}
LiveEnvs == UNION {envs[r] : r \in Regions}
\* A refusal is decided by the recorded inputs, not by the action's own verdict.
Refused == ~last.allow \/ ~last.net \/ (last.kind = "updateApp" /\ last.current # prior.latest[last.a])

Init == /\ apps = [r \in Regions |-> {}]
        /\ latest = [a \in Apps |-> 0]
        /\ defs = [a \in Apps |-> NoDefs]
        /\ envs = [r \in Regions |-> {}]
        /\ envName = [e \in Envs |-> None]
        /\ prior = Snapshot
        /\ last = NoOp

CreateApp(r, a, d, allow) ==
  LET ok == allow /\ a \notin LiveApps /\ Cardinality(apps[r]) < Quota
  IN /\ prior' = Snapshot
     /\ apps' = IF ok THEN [apps EXCEPT ![r] = @ \cup {a}] ELSE apps
     /\ latest' = IF ok THEN [latest EXCEPT ![a] = 1] ELSE latest
     /\ defs' = IF ok THEN [defs EXCEPT ![a] = [v \in Versions |-> IF v = 1 THEN d ELSE None]] ELSE defs
     /\ last' = Op("createApp", r, a, allow, 0, TRUE, d)
     /\ UNCHANGED <<envs, envName>>

\* d = Keep is an update that changes only the description: the new version
\* copies the previous version's definition.
UpdateApp(r, a, current, d, allow) ==
  LET stale == current # latest[a]
      ok == allow /\ a \in apps[r] /\ ~stale /\ latest[a] < MaxV
      next == latest[a] + 1
  IN /\ prior' = Snapshot
     /\ latest' = IF ok THEN [latest EXCEPT ![a] = next] ELSE latest
     /\ defs' = IF ok THEN [defs EXCEPT ![a][next] = IF d = Keep THEN defs[a][latest[a]] ELSE d] ELSE defs
     /\ last' = Op("updateApp", r, a, allow, current, TRUE, d)
     /\ UNCHANGED <<apps, envs, envName>>

DeleteApp(r, a, allow) ==
  LET ok == allow /\ a \in apps[r]
  IN /\ prior' = Snapshot
     /\ apps' = IF ok THEN [apps EXCEPT ![r] = @ \ {a}] ELSE apps
     /\ latest' = IF ok THEN [latest EXCEPT ![a] = 0] ELSE latest
     /\ defs' = IF ok THEN [defs EXCEPT ![a] = NoDefs] ELSE defs
     /\ last' = Op("deleteApp", r, a, allow, 0, TRUE, None)
     /\ UNCHANGED <<envs, envName>>

\* net is whether every subnet and security group resolved to one VPC in the
\* native EC2 store of Region r.
CreateEnv(r, e, n, allow, net) ==
  LET ok == allow /\ net /\ e \notin LiveEnvs /\ Cardinality(envs[r]) < Quota
            /\ \A other \in LiveEnvs : envName[other] # n
  IN /\ prior' = Snapshot
     /\ envs' = IF ok THEN [envs EXCEPT ![r] = @ \cup {e}] ELSE envs
     /\ envName' = IF ok THEN [envName EXCEPT ![e] = n] ELSE envName
     /\ last' = Op("createEnv", r, AnyApp, allow, 0, net, None)
     /\ UNCHANGED <<apps, latest, defs>>

DeleteEnv(r, e, allow) ==
  LET ok == allow /\ e \in envs[r]
  IN /\ prior' = Snapshot
     /\ envs' = IF ok THEN [envs EXCEPT ![r] = @ \ {e}] ELSE envs
     /\ envName' = IF ok THEN [envName EXCEPT ![e] = None] ELSE envName
     /\ last' = Op("deleteEnv", r, AnyApp, allow, 0, TRUE, None)
     /\ UNCHANGED <<apps, latest, defs>>

Next ==
  \E r \in Regions, allow \in BOOLEAN :
    \/ \E a \in Apps, d \in Defs : CreateApp(r, a, d, allow)
    \/ \E a \in Apps, current \in 1..MaxV, d \in Defs \cup {Keep} : UpdateApp(r, a, current, d, allow)
    \/ \E a \in Apps : DeleteApp(r, a, allow)
    \/ \E e \in Envs, n \in Names, net \in BOOLEAN : CreateEnv(r, e, n, allow, net)
    \/ \E e \in Envs : DeleteEnv(r, e, allow)

Spec == Init /\ [][Next]_vars

TypeOK ==
  /\ apps \in [Regions -> SUBSET Apps]
  /\ latest \in [Apps -> 0..MaxV]
  /\ defs \in [Apps -> [Versions -> Defs \cup {None}]]
  /\ envs \in [Regions -> SUBSET Envs]
  /\ envName \in [Envs -> Names \cup {None}]

\* An application or environment lives in exactly one Region.
RegionIsolation ==
  \A r1, r2 \in Regions : r1 # r2 => apps[r1] \cap apps[r2] = {} /\ envs[r1] \cap envs[r2] = {}

WithinQuota == \A r \in Regions : Cardinality(apps[r]) <= Quota /\ Cardinality(envs[r]) <= Quota

\* Every version up to the latest keeps a definition; a deleted application
\* keeps none.
VersionsKept ==
  \A a \in Apps :
    /\ a \in LiveApps => \A v \in Versions : (v <= latest[a]) <=> (defs[a][v] # None)
    /\ a \notin LiveApps => latest[a] = 0 /\ defs[a] = NoDefs

\* A stored definition never changes while it is stored.
DefinitionsImmutable ==
  \A a \in Apps, v \in Versions :
    prior.defs[a][v] # None /\ defs[a][v] # None => defs[a][v] = prior.defs[a][v]

\* The version an update adds holds the new definition, or for a
\* description-only update the previous version's definition.
UpdateStoresDefinition ==
  \A a \in Apps :
    last.kind = "updateApp" /\ latest[a] = prior.latest[a] + 1 =>
      defs[a][latest[a]] = IF last.d = Keep THEN prior.defs[a][prior.latest[a]] ELSE last.d

UniqueEnvNames == \A e1, e2 \in LiveEnvs : e1 # e2 => envName[e1] # envName[e2]

\* A denied request, a stale update or an unresolved network changes nothing.
RefusedFrame == Refused => Snapshot = prior
==============================================================================
