--------------------- MODULE ComputeOptimizerEnrollment ---------------------
EXTENDS Naturals, FiniteSets
VARIABLES clock, status, updated, last
vars == <<clock,status,updated,last>>
Regions == {"r1","r2"}
\* The operator file: each entry is an instance recommendation of one Region.
File == {[id |-> "a", region |-> "r1"], [id |-> "b", region |-> "r2"]}
Statuses == {"Inactive","Active"}
None == [op |-> "none", region |-> "r1", kind |-> "none", served |-> {}, told |-> "none",
         before |-> [r \in Regions |-> "Inactive"], stamps |-> [r \in Regions |-> 0]]
Init == clock=1 /\ status=[r \in Regions |-> "Inactive"] /\ updated=[r \in Regions |-> 0] /\ last=None

Seen(op, r, kind, served, told) ==
  [op |-> op, region |-> r, kind |-> kind, served |-> served, told |-> told, before |-> status, stamps |-> updated]

\* UpdateEnrollmentStatus: validation, then authorization, then one write.
Update(r, s, valid, allowed) ==
  /\ IF ~valid \/ ~allowed
     THEN /\ last' = Seen("update", r, IF valid THEN "denied" ELSE "invalid", {}, "none")
          /\ UNCHANGED <<status,updated>>
     ELSE IF status[r] = s
     THEN /\ last' = Seen("update", r, "repeat", {}, s)
          /\ UNCHANGED <<status,updated>>
     ELSE /\ status' = [status EXCEPT ![r] = s]
          /\ updated' = [updated EXCEPT ![r] = clock]
          /\ last' = Seen("update", r, "changed", {}, s)
  /\ UNCHANGED clock

\* GetEC2InstanceRecommendations: authorization, then the opt-in check.
Read(r, allowed) ==
  /\ IF ~allowed
     THEN last' = Seen("read", r, "denied", {}, "none")
     ELSE IF status[r] # "Active"
     THEN last' = Seen("read", r, "optin", {}, "Inactive")
     ELSE last' = Seen("read", r, "served", {e \in File : e.region = r}, "Active")
  /\ UNCHANGED <<clock,status,updated>>

Tick == /\ clock < 3 /\ clock' = clock + 1 /\ UNCHANGED <<status,updated,last>>

Next == Tick \/ (\E r \in Regions, s \in Statuses, valid \in BOOLEAN, allowed \in BOOLEAN : Update(r, s, valid, allowed))
        \/ (\E r \in Regions, allowed \in BOOLEAN : Read(r, allowed)) \/ UNCHANGED vars

TypeOK == /\ clock \in 1..3
          /\ \A r \in Regions : status[r] \in Statuses /\ updated[r] \in 0..3
          /\ last.kind \in {"none","denied","invalid","repeat","changed","optin","served"}
RecommendationsNeedOptIn == last.kind = "served" => status[last.region] = "Active"
ServedFromOwnRegionOnly == \A e \in last.served : e.region = last.region
RefusedChangesNothing == last.kind \in {"denied","invalid"} => (status = last.before /\ updated = last.stamps)
DeniedLearnsNothing == last.kind = "denied" => (last.served = {} /\ last.told = "none")
RegionsAreIsolated == last.op = "update" =>
                        \A r \in Regions \ {last.region} : status[r] = last.before[r] /\ updated[r] = last.stamps[r]
RepeatKeepsTimestamp == last.kind = "repeat" => (status = last.before /\ updated = last.stamps)
NeverOptedInHasNoTimestamp == \A r \in Regions : updated[r] = 0 => status[r] = "Inactive"
=============================================================================
