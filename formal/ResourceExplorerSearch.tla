---------------------------- MODULE ResourceExplorerSearch ----------------------------
EXTENDS Naturals, FiniteSets
\* One Search over the stored inventory. Resources live in Region a, Region b or
\* nowhere (global). Each Region has no index, a LOCAL index or the AGGREGATOR
\* index. A view has a filter (all resources, or only Region a). A search reads
\* the inventory at the instant of the request; nothing is indexed in advance.
Regions == {"a","b"}
Resources == {"ra","rb","rg"}
Reg(r) == IF r = "ra" THEN "a" ELSE IF r = "rb" THEN "b" ELSE "g"
VARIABLES exists, idx, filter, view, dflt, last
vars == <<exists,idx,filter,view,dflt,last>>
NoSearch == [out |-> "none", ans |-> {}, kind |-> "supported", authz |-> TRUE, region |-> "a",
             snapExists |-> {}, snapIdx |-> [x \in Regions |-> "none"], snapFilter |-> "all", explicit |-> TRUE]
Init == /\ exists = {} /\ idx = [x \in Regions |-> "none"] /\ filter \in {"all","a"}
        /\ view = "present" /\ dflt = FALSE /\ last = NoSearch

Covered(i, region) == IF i[region] = "AGG" THEN {x \in Regions : i[x] # "none"} ELSE {region}
InScope(e, i, region) == {r \in e : Reg(r) = "g" \/ Reg(r) \in Covered(i, region)}
Matching(e, i, f, region) == {r \in InScope(e, i, region) : f = "all" \/ Reg(r) = "a"}

Search(region, kind, authz, explicit) ==
  LET out == IF ~authz THEN "denied"
             ELSE IF kind = "unsupported" THEN "refused"
             ELSE IF explicit /\ view = "gone" THEN "notfound"
             ELSE IF ~explicit /\ ~dflt THEN "unauthorized"
             ELSE IF idx[region] = "none" THEN "notfound"
             ELSE "ok"
  IN /\ last' = [out |-> out, ans |-> IF out = "ok" THEN Matching(exists, idx, filter, region) ELSE {},
                 kind |-> kind, authz |-> authz, region |-> region, snapExists |-> exists, snapIdx |-> idx,
                 snapFilter |-> filter, explicit |-> explicit]
     /\ UNCHANGED <<exists,idx,filter,view,dflt>>

Create(r) == /\ r \notin exists /\ exists' = exists \cup {r} /\ UNCHANGED <<idx,filter,view,dflt,last>>
Delete(r) == /\ r \in exists /\ exists' = exists \ {r} /\ UNCHANGED <<idx,filter,view,dflt,last>>
SetIndex(x, t) == /\ idx' = [idx EXCEPT ![x] = t]
                  /\ (t = "AGG" => \A y \in Regions \ {x} : idx[y] # "AGG")
                  /\ UNCHANGED <<exists,filter,view,dflt,last>>
Associate == /\ view = "present" /\ dflt' = TRUE /\ UNCHANGED <<exists,idx,filter,view,last>>
DeleteView == /\ view = "present" /\ view' = "gone" /\ dflt' = FALSE /\ UNCHANGED <<exists,idx,filter,last>>

Next == \/ \E r \in Resources : Create(r) \/ Delete(r)
        \/ \E x \in Regions, t \in {"none","LOCAL","AGG"} : SetIndex(x, t)
        \/ Associate \/ DeleteView
        \/ \E region \in Regions, kind \in {"supported","unsupported"}, authz \in BOOLEAN, explicit \in BOOLEAN :
              Search(region, kind, authz, explicit)

TypeOK == /\ exists \subseteq Resources /\ filter \in {"all","a"} /\ view \in {"present","gone"} /\ dflt \in BOOLEAN
          /\ last.out \in {"none","ok","denied","refused","notfound","unauthorized"}
\* Nothing is invented: every answer is a stored resource of the request instant.
Stored == last.out = "ok" => last.ans \subseteq last.snapExists
\* A local index answers for its own Region and global resources only.
RegionIsolation == last.out = "ok" /\ last.snapIdx[last.region] = "LOCAL" =>
                   \A r \in last.ans : Reg(r) \in {last.region, "g"}
\* An aggregator answers only for Regions that have an index.
IndexedRegionsOnly == last.out = "ok" => \A r \in last.ans : Reg(r) = "g" \/ last.snapIdx[Reg(r)] # "none"
FilterHonoured == last.out = "ok" /\ last.snapFilter = "a" => \A r \in last.ans : Reg(r) = "a"
\* Every stored resource the index covers and the filter admits is answered.
Complete == last.out = "ok" =>
            \A r \in last.snapExists :
              ((Reg(r) = "g" \/ Reg(r) = last.region \/ (last.snapIdx[last.region] = "AGG" /\ last.snapIdx[Reg(r)] # "none"))
               /\ (last.snapFilter = "all" \/ Reg(r) = "a")) => r \in last.ans
NoIndexNoAnswer == last.out = "ok" => last.snapIdx[last.region] # "none"
\* A denied, refused or failed search discloses nothing.
NoDisclosure == last.out # "ok" => last.ans = {}
UnsupportedRefused == last.kind = "unsupported" => last.out \in {"refused","denied"}
DefaultNeedsView == dflt => view = "present"
SingleAggregator == Cardinality({x \in Regions : idx[x] = "AGG"}) <= 1
====
