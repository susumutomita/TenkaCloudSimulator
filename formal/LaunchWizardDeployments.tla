------------------------ MODULE LaunchWizardDeployments ------------------------
EXTENDS Naturals, FiniteSets
VARIABLES deps, removed
vars == <<deps,removed>>
Regions == {"r1","r2"}
Ids == {1,2,3}
Limit == 1
Absent == [st |-> "none", reg |-> "none", valid |-> FALSE, auth |-> FALSE, dry |-> FALSE, evt |-> "none"]
Init == deps = [i \in Ids |-> Absent] /\ removed = {}

Live(i) == deps[i].st = "FAILED"
Active(r) == Cardinality({i \in Ids : Live(i) /\ deps[i].reg = r})

\* CreateDeployment signed for Region r. A denied, invalid or dry-run request,
\* or one over the Region's active quota, stores nothing. A stored deployment is
\* never provisioned: it is FAILED with a failed provisioning event.
Create(r, i, valid, auth, dry) ==
  /\ deps[i].st = "none"
  /\ IF auth /\ valid /\ ~dry /\ Active(r) < Limit
     THEN deps' = [deps EXCEPT ![i] = [st |-> "FAILED", reg |-> r, valid |-> valid, auth |-> auth, dry |-> dry, evt |-> "failed"]]
     ELSE UNCHANGED deps
  /\ UNCHANGED removed

\* DeleteDeployment signed for Region r finds only a deployment of r; it removes
\* the deployment and its events, and the identifier is never used again.
Delete(r, i) ==
  /\ Live(i)
  /\ deps[i].reg = r
  /\ deps' = [deps EXCEPT ![i] = [@ EXCEPT !.st = "gone", !.evt = "none"]]
  /\ removed' = removed \cup {<<r, deps[i].reg>>}

Next == (\E r \in Regions, i \in Ids, v \in BOOLEAN, a \in BOOLEAN, d \in BOOLEAN : Create(r, i, v, a, d))
        \/ (\E r \in Regions, i \in Ids : Delete(r, i)) \/ UNCHANGED vars

TypeOK == /\ \A i \in Ids : deps[i].st \in {"none","FAILED","gone"} /\ deps[i].evt \in {"none","failed","completed"}
          /\ removed \subseteq Regions \X Regions
ActiveQuotaPerRegion == \A r \in Regions : Active(r) <= Limit
OnlyValidSpecifications == \A i \in Ids : Live(i) => deps[i].valid
OnlyAuthorizedWrites == \A i \in Ids : Live(i) => deps[i].auth
DryRunStoresNothing == \A i \in Ids : Live(i) => ~deps[i].dry
NeverProvisioned == \A i \in Ids : Live(i) => deps[i].evt = "failed"
CleanupRemovesEvents == \A i \in Ids : ~Live(i) => deps[i].evt = "none"
RegionIsolation == \A p \in removed : p[1] = p[2]
=============================================================================
