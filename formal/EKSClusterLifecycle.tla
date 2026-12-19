------------------------- MODULE EKSClusterLifecycle -------------------------
EXTENDS Naturals
CONSTANTS Regions
VARIABLES cluster, mode, ng, entry, assoc, stamp, changed, where, touched
vars == <<cluster, mode, ng, entry, assoc, stamp, changed, where, touched>>
state == <<cluster, mode, ng, entry, assoc>>
Phases == {"none","CREATING","ACTIVE","DELETING"}
Decisions == {"allow","deny","implicit"}

Init == /\ cluster = [r \in Regions |-> "none"] /\ mode = [r \in Regions |-> "CONFIG_MAP"]
        /\ ng = [r \in Regions |-> "none"] /\ entry = [r \in Regions |-> FALSE]
        /\ assoc = [r \in Regions |-> FALSE] /\ stamp = "allow" /\ changed = FALSE
        /\ where = (CHOOSE r \in Regions : TRUE) /\ touched = {}

\* Every request records its decision and Region; what changed is derived.
Record(r, d) == /\ stamp' = d /\ where' = r
                /\ touched' = {x \in Regions : cluster'[x] # cluster[x] \/ mode'[x] # mode[x]
                                 \/ ng'[x] # ng[x] \/ entry'[x] # entry[x] \/ assoc'[x] # assoc[x]}
                /\ changed' = (touched' # {})

Refuse(r, d) == /\ UNCHANGED state /\ Record(r, d)

CreateCluster(r, m, d) ==
  IF d = "allow" /\ cluster[r] = "none"
  THEN /\ cluster' = [cluster EXCEPT ![r] = "CREATING"] /\ mode' = [mode EXCEPT ![r] = m]
       /\ UNCHANGED <<ng, entry, assoc>> /\ Record(r, d)
  ELSE Refuse(r, d)

\* The engine clock passes one settle interval in Region r.
Tick(r) == /\ cluster' = [cluster EXCEPT ![r] = CASE cluster[r] = "CREATING" -> "ACTIVE"
                                                   [] cluster[r] = "DELETING" -> "none"
                                                   [] OTHER -> cluster[r]]
           /\ ng' = [ng EXCEPT ![r] = CASE ng[r] = "CREATING" -> "ACTIVE"
                                         [] ng[r] = "DELETING" -> "none"
                                         [] OTHER -> ng[r]]
           /\ UNCHANGED <<mode, entry, assoc>> /\ Record(r, "allow")

CreateNodegroup(r, d) ==
  IF d = "allow" /\ cluster[r] = "ACTIVE" /\ ng[r] = "none"
  THEN /\ ng' = [ng EXCEPT ![r] = "CREATING"] /\ UNCHANGED <<cluster, mode, entry, assoc>> /\ Record(r, d)
  ELSE Refuse(r, d)

DeleteNodegroup(r, d) ==
  IF d = "allow" /\ ng[r] \in {"CREATING","ACTIVE"}
  THEN /\ ng' = [ng EXCEPT ![r] = "DELETING"] /\ UNCHANGED <<cluster, mode, entry, assoc>> /\ Record(r, d)
  ELSE Refuse(r, d)

DeleteCluster(r, d) ==
  IF d = "allow" /\ cluster[r] \in {"CREATING","ACTIVE"} /\ ng[r] = "none"
  THEN /\ cluster' = [cluster EXCEPT ![r] = "DELETING"]
       /\ entry' = [entry EXCEPT ![r] = FALSE] /\ assoc' = [assoc EXCEPT ![r] = FALSE]
       /\ UNCHANGED <<mode, ng>> /\ Record(r, d)
  ELSE Refuse(r, d)

CreateEntry(r, d) ==
  IF d = "allow" /\ cluster[r] = "ACTIVE" /\ mode[r] = "API" /\ ~entry[r]
  THEN /\ entry' = [entry EXCEPT ![r] = TRUE] /\ UNCHANGED <<cluster, mode, ng, assoc>> /\ Record(r, d)
  ELSE Refuse(r, d)

Associate(r, d) ==
  IF d = "allow" /\ entry[r]
  THEN /\ assoc' = [assoc EXCEPT ![r] = TRUE] /\ UNCHANGED <<cluster, mode, ng, entry>> /\ Record(r, d)
  ELSE Refuse(r, d)

DeleteEntry(r, d) ==
  IF d = "allow" /\ entry[r]
  THEN /\ entry' = [entry EXCEPT ![r] = FALSE] /\ assoc' = [assoc EXCEPT ![r] = FALSE]
       /\ UNCHANGED <<cluster, mode, ng>> /\ Record(r, d)
  ELSE Refuse(r, d)

Next == \E r \in Regions, d \in Decisions :
          \/ \E m \in {"CONFIG_MAP","API"} : CreateCluster(r, m, d)
          \/ Tick(r) \/ CreateNodegroup(r, d) \/ DeleteNodegroup(r, d) \/ DeleteCluster(r, d)
          \/ CreateEntry(r, d) \/ Associate(r, d) \/ DeleteEntry(r, d)

TypeOK == /\ cluster \in [Regions -> Phases] /\ ng \in [Regions -> Phases]
          /\ mode \in [Regions -> {"CONFIG_MAP","API"}] /\ entry \in [Regions -> BOOLEAN]
          /\ assoc \in [Regions -> BOOLEAN] /\ stamp \in Decisions /\ changed \in BOOLEAN
          /\ where \in Regions /\ touched \subseteq Regions
NodegroupNeedsActiveCluster == \A r \in Regions : ng[r] # "none" => cluster[r] = "ACTIVE"
EntriesNeedAPIModeCluster == \A r \in Regions : entry[r] => (mode[r] = "API" /\ cluster[r] = "ACTIVE")
NoOrphanAssociation == \A r \in Regions : assoc[r] => entry[r]
AuthorizedWrites == changed => stamp = "allow"
RegionIsolation == touched \subseteq {where}
=============================================================================
