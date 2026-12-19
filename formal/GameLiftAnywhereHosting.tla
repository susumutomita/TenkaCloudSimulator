------------------------ MODULE GameLiftAnywhereHosting ------------------------
\* Bounded model of Amazon GameLift Servers builds, Anywhere fleets and
\* registered computes in internal/aws/catalog/gamelift_hosting.go and
\* gamelift_fleets.go: two Regions, two fleet IDs, two compute names, one
\* build ID with a readable and an unreadable storage location, and quotas of
\* FleetMax fleets per Region and ComputeMax computes per fleet. Every request
\* carries an authorization decision; "changed" is computed from the state
\* before and after the step, so it observes what a refused request did.
EXTENDS Naturals, FiniteSets
CONSTANTS FleetMax, ComputeMax
VARIABLES fleets, computes, builds, last
vars == <<fleets, computes, builds, last>>
Regions == {"east", "tokyo"}
FleetIds == {"f1", "f2"}
Names == {"n1", "n2"}
BuildIds == {"b1"}
Files == {"readable", "unreadable"}
Ops == {"none", "createFleet", "register", "deregister", "deleteFleet", "createBuild", "deleteBuild"}

state == <<fleets, computes, builds>>
\* The part of the state that belongs to one Region.
Part(r) == <<fleets[r], computes[r], builds[r]>>
ComputesOf(r, f) == {c \in computes[r] : c[1] = f}

Init == /\ fleets = [r \in Regions |-> {}]
        /\ computes = [r \in Regions |-> {}]
        /\ builds = [r \in Regions |-> {}]
        /\ last = [op |-> "none", region |-> "east", allowed |-> TRUE, changed |-> FALSE, other |-> FALSE]

\* Record the step: whether it was allowed, whether it changed any state and
\* whether it changed a Region other than its own.
Record(op, r, allowed) ==
  last' = [op |-> op, region |-> r, allowed |-> allowed,
           changed |-> (<<fleets', computes', builds'>> # state),
           other |-> \E o \in Regions \ {r} : <<fleets'[o], computes'[o], builds'[o]>> # Part(o)]

CreateFleet(r, f, allowed) ==
  /\ IF allowed /\ f \notin fleets[r] /\ Cardinality(fleets[r]) < FleetMax
     THEN fleets' = [fleets EXCEPT ![r] = @ \cup {f}]
     ELSE fleets' = fleets
  /\ UNCHANGED <<computes, builds>>
  /\ Record("createFleet", r, allowed)

Register(r, f, n, allowed) ==
  /\ IF allowed /\ f \in fleets[r] /\ <<f, n>> \notin computes[r] /\ Cardinality(ComputesOf(r, f)) < ComputeMax
     THEN computes' = [computes EXCEPT ![r] = @ \cup {<<f, n>>}]
     ELSE computes' = computes
  /\ UNCHANGED <<fleets, builds>>
  /\ Record("register", r, allowed)

Deregister(r, f, n, allowed) ==
  /\ IF allowed THEN computes' = [computes EXCEPT ![r] = @ \ {<<f, n>>}] ELSE computes' = computes
  /\ UNCHANGED <<fleets, builds>>
  /\ Record("deregister", r, allowed)

\* Deleting a fleet removes its registered computes in the same transaction.
DeleteFleet(r, f, allowed) ==
  /\ IF allowed /\ f \in fleets[r]
     THEN /\ fleets' = [fleets EXCEPT ![r] = @ \ {f}]
          /\ computes' = [computes EXCEPT ![r] = @ \ ComputesOf(r, f)]
     ELSE /\ fleets' = fleets
          /\ computes' = computes
  /\ UNCHANGED builds
  /\ Record("deleteFleet", r, allowed)

\* A build is stored only when the storage role can read the file.
CreateBuild(r, b, file, allowed) ==
  /\ IF allowed /\ file = "readable"
     THEN builds' = [builds EXCEPT ![r] = @ \cup {<<b, file>>}]
     ELSE builds' = builds
  /\ UNCHANGED <<fleets, computes>>
  /\ Record("createBuild", r, allowed)

DeleteBuild(r, b, allowed) ==
  /\ IF allowed THEN builds' = [builds EXCEPT ![r] = {x \in @ : x[1] # b}] ELSE builds' = builds
  /\ UNCHANGED <<fleets, computes>>
  /\ Record("deleteBuild", r, allowed)

Next == \E r \in Regions, f \in FleetIds, n \in Names, b \in BuildIds, file \in Files, a \in BOOLEAN :
          \/ CreateFleet(r, f, a)
          \/ Register(r, f, n, a)
          \/ Deregister(r, f, n, a)
          \/ DeleteFleet(r, f, a)
          \/ CreateBuild(r, b, file, a)
          \/ DeleteBuild(r, b, a)

TypeOK == /\ \A r \in Regions : fleets[r] \subseteq FleetIds /\ computes[r] \subseteq FleetIds \X Names
                                /\ builds[r] \subseteq BuildIds \X Files
          /\ last.op \in Ops /\ last.region \in Regions
NoOrphanComputes == \A r \in Regions : \A c \in computes[r] : c[1] \in fleets[r]
FleetQuota == \A r \in Regions : Cardinality(fleets[r]) <= FleetMax
ComputeQuota == \A r \in Regions, f \in FleetIds : Cardinality(ComputesOf(r, f)) <= ComputeMax
ReadableBuildsOnly == \A r \in Regions : \A x \in builds[r] : x[2] = "readable"
DeniedChangesNothing == ~last.allowed => ~last.changed
RegionIsolation == ~last.other
=============================================================================
