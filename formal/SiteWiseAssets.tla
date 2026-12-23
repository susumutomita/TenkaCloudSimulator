---------------------------- MODULE SiteWiseAssets ----------------------------
(* AWS IoT SiteWise asset models, assets, associations and ingestion of
   internal/aws/catalog/sitewise.go and sitewise_values.go. Region r1 runs
   every operation; the peer Region r2 runs model operations, so an operation
   of either Region could touch the other. Each request carries one IAM
   decision, a validation outcome folded into its guard and a storage outcome;
   a refused or failed request writes nothing. Model m1 has a hierarchy for
   assets of m2, and m2 one for assets of m2 itself. An ingested value carries
   its timestamp relative to the engine clock: -1 is 7 days in the past, 1 is
   10 minutes in the future, -2 and 2 lie outside the window. Time passing
   makes CREATING resources ACTIVE. *)
EXTENDS Naturals, Integers

Regions == {"r1", "r2"}
Models == {"m1", "m2"}
Assets == {"a1", "a2"}
NONE == "none"
Deltas == {-2, -1, 0, 1, 2}
Decisions == {"allow", "deny", "implicit"}

Accepts(pm, cm) == (pm = "m1" /\ cm = "m2") \/ (pm = "m2" /\ cm = "m2")
Children(m) == IF m = "m1" THEN {"m2"} ELSE {"m2"}

VARIABLES st, prior, last
vars == <<st, prior, last>>

Init == /\ st = [models |-> [r \in Regions |-> {}], mactive |-> [r \in Regions |-> {}],
                 model |-> [r \in Regions |-> [a \in Assets |-> NONE]], aactive |-> [r \in Regions |-> {}],
                 parent |-> [r \in Regions |-> [a \in Assets |-> NONE]], values |-> [r \in Regions |-> {}]]
        /\ prior = st
        /\ last = [kind |-> "none", region |-> NONE, ok |-> TRUE, delta |-> 0, a |-> NONE, b |-> NONE]

\* One request: it writes next only when allowed, valid and durable. ok is the
\* implementation's commit decision; permitted is the specified one.
Apply(r, kind, a, b, d0, valid, decision, durable, next) ==
  LET ok == decision = "allow" /\ valid /\ durable
      permitted == durable /\ valid /\ decision \notin {"deny", "implicit"} IN
  /\ prior' = st
  /\ st' = IF ok THEN next ELSE st
  /\ last' = [kind |-> kind, region |-> r, ok |-> permitted, delta |-> d0, a |-> a, b |-> b]

Live(r, a) == st.model[r][a] # NONE

CreateModel(r, m, d, w) ==
  Apply(r, "createModel", m, NONE, 0, m \notin st.models[r] /\ \A c \in Children(m) : c = m \/ c \in st.models[r], d, w,
        [st EXCEPT !.models[r] = @ \cup {m}, !.mactive[r] = @ \ {m}])

\* DeleteAssetModel refuses a model with assets or one another model's hierarchy names.
DeleteModel(r, m, d, w) ==
  Apply(r, "deleteModel", m, NONE, 0, m \in st.models[r] /\ \A a \in Assets : st.model[r][a] # m
                                      /\ \A o \in st.models[r] \ {m} : m \notin Children(o), d, w,
        [st EXCEPT !.models[r] = @ \ {m}, !.mactive[r] = @ \ {m}])

CreateAsset(r, a, m, d, w) ==
  Apply(r, "createAsset", a, m, 0, ~Live(r, a) /\ m \in st.mactive[r], d, w,
        [st EXCEPT !.model[r][a] = m, !.aactive[r] = @ \ {a}])

\* DeleteAsset refuses an asset with a parent or children and removes its values.
DeleteAsset(r, a, d, w) ==
  Apply(r, "deleteAsset", a, NONE, 0, Live(r, a) /\ st.parent[r][a] = NONE /\ \A c \in Assets : st.parent[r][c] # a, d, w,
        [st EXCEPT !.model[r][a] = NONE, !.aactive[r] = @ \ {a}, !.values[r] = @ \ {a}])

Associate(r, p, c, d, w) ==
  Apply(r, "associate", p, c, 0, Live(r, p) /\ Live(r, c) /\ {p, c} \subseteq st.aactive[r]
                                 /\ Accepts(st.model[r][p], st.model[r][c]) /\ st.parent[r][c] = NONE
                                 /\ c # p /\ st.parent[r][p] # c, d, w,
        [st EXCEPT !.parent[r][c] = p])

Disassociate(r, p, c, d, w) ==
  Apply(r, "disassociate", p, c, 0, st.parent[r][c] = p, d, w, [st EXCEPT !.parent[r][c] = NONE])

\* An ingested value lies inside [-7 days, +10 minutes] of the engine clock.
Ingest(r, a, delta, d, w) ==
  Apply(r, "ingest", a, NONE, delta, Live(r, a) /\ a \in st.aactive[r] /\ delta \in -1..1, d, w,
        [st EXCEPT !.values[r] = @ \cup {a}])

\* The engine clock passes the transition window: everything in r is ACTIVE.
Settle(r) == /\ st' = [st EXCEPT !.mactive[r] = st.models[r], !.aactive[r] = {a \in Assets : Live(r, a)}]
             /\ prior' = st
             /\ last' = [kind |-> "settle", region |-> r, ok |-> TRUE, delta |-> 0, a |-> NONE, b |-> NONE]

Next ==
  \E d \in Decisions, w \in BOOLEAN :
    \/ \E r \in Regions, m \in Models : CreateModel(r, m, d, w) \/ DeleteModel(r, m, d, w)
    \/ \E a \in Assets, m \in Models : CreateAsset("r1", a, m, d, w)
    \/ \E a \in Assets : DeleteAsset("r1", a, d, w)
    \/ \E p, c \in Assets : Associate("r1", p, c, d, w) \/ Disassociate("r1", p, c, d, w)
    \/ \E a \in Assets, delta \in Deltas : Ingest("r1", a, delta, d, w)
    \/ \E r \in Regions : Settle(r)

TypeOK == /\ \A r \in Regions : /\ st.models[r] \subseteq Models /\ st.mactive[r] \subseteq st.models[r]
                                /\ \A a \in Assets : st.model[r][a] \in Models \cup {NONE} /\ st.parent[r][a] \in Assets \cup {NONE}
          /\ last.ok \in BOOLEAN
\* A refused or failed request leaves every Region as it was.
FailedWriteFrame == ~last.ok => st = prior
\* Every asset's model exists in its Region.
AssetModelExists == \A r \in Regions, a \in Assets : st.model[r][a] # NONE => st.model[r][a] \in st.models[r]
\* Every model named by a hierarchy of a stored model exists.
HierarchyChildExists == \A r \in Regions : \A m \in st.models[r] : Children(m) \subseteq st.models[r]
\* Associations join live assets through a hierarchy that accepts the child.
AssociationValid == \A r \in Regions, c \in Assets :
  st.parent[r][c] # NONE => (Live(r, c) /\ Live(r, st.parent[r][c]) /\ Accepts(st.model[r][st.parent[r][c]], st.model[r][c]))
\* The asset hierarchy has no cycle.
Acyclic == \A r \in Regions, a \in Assets : st.parent[r][a] # a /\ (st.parent[r][a] # NONE => st.parent[r][st.parent[r][a]] # a)
\* Only live assets hold values; a deleted asset takes its values with it.
ValuesOfLiveAssets == \A r \in Regions : \A a \in st.values[r] : Live(r, a)
\* A value is accepted only inside the documented timestamp window.
TimestampWindow == (last.ok /\ last.kind = "ingest") => last.delta \in -1..1
\* Assets are created from ACTIVE models and associated and fed only when ACTIVE.
ActiveOnly == /\ (last.ok /\ last.kind = "createAsset") => last.b \in prior.mactive[last.region]
              /\ (last.ok /\ last.kind \in {"associate", "ingest"}) => last.a \in prior.aactive[last.region]
\* A request changes only the Region it was sent to.
RegionFrame == last.region # NONE =>
  \A r \in Regions \ {last.region} :
    st.models[r] = prior.models[r] /\ st.model[r] = prior.model[r] /\ st.parent[r] = prior.parent[r] /\ st.values[r] = prior.values[r]
===============================================================================
