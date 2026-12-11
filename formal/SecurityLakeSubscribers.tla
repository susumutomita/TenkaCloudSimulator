----------------------------- MODULE SecurityLakeSubscribers -----------------------------
\* Amazon Security Lake configuration: per-Region data lakes, AWS log sources
\* and subscribers. Authorization, validation and the storage commit decide
\* each write; a refused write changes nothing.
EXTENDS Naturals, FiniteSets
VARIABLES lakes, srcs, subs, pl, ps, pb, op, at, tgt, permit
vars == <<lakes,srcs,subs,pl,ps,pb,op,at,tgt,permit>>
Regions == {"r1","r2"}
Sources == {"s1","s2"}
SubIds == {1}
MaxSources == 1
None == [region |-> "none", sources |-> {}]
SubValues == {None} \cup [region : Regions, sources : SUBSET Sources]
Auth == {"allow","deny","implicit"}
Init == /\ lakes = {} /\ srcs = [r \in Regions |-> {}] /\ subs = [i \in SubIds |-> None]
        /\ pl = lakes /\ ps = srcs /\ pb = subs
        /\ op = "none" /\ at = "r1" /\ tgt = 1 /\ permit = FALSE

Step(name, r, i, legit, ok, l2, s2, b2) ==
  /\ op' = name /\ at' = r /\ tgt' = i /\ permit' = legit
  /\ pl' = lakes /\ ps' = srcs /\ pb' = subs
  /\ lakes' = IF ok THEN l2 ELSE lakes
  /\ srcs' = IF ok THEN s2 ELSE srcs
  /\ subs' = IF ok THEN b2 ELSE subs

CreateLake(r,auth,durable) ==
  LET legit == auth="allow" /\ durable
      ok == auth="allow" /\ durable
  IN Step("createLake", r, 1, legit, ok, lakes \cup {r}, srcs, subs)

DeleteLake(r,auth,durable) ==
  LET legit == auth="allow" /\ durable /\ r \in lakes
      ok == auth="allow" /\ durable /\ r \in lakes
  IN Step("deleteLake", r, 1, legit, ok, lakes \ {r}, srcs, subs)

Enable(r,s,auth,durable) ==
  LET legit == auth="allow" /\ r \in lakes /\ durable
      ok == auth="allow" /\ r \in lakes /\ durable
  IN Step("enable", r, 1, legit, ok, lakes, [srcs EXCEPT ![r] = @ \cup {s}], subs)

Disable(r,s,auth,durable) ==
  LET legit == auth="allow" /\ durable /\ s \in srcs[r]
      ok == auth="allow" /\ durable /\ s \in srcs[r]
  IN Step("disable", r, 1, legit, ok, lakes, [srcs EXCEPT ![r] = @ \ {s}], subs)

CreateSub(i,r,S,auth,valid,durable) ==
  LET legit == auth="allow" /\ valid /\ durable /\ subs[i]=None /\ r \in lakes /\ S \subseteq srcs[r] /\ Cardinality(S) <= MaxSources
      ok == auth="allow" /\ valid /\ durable /\ subs[i]=None /\ r \in lakes /\ S \subseteq srcs[r] /\ Cardinality(S) <= MaxSources
  IN Step("createSub", r, i, legit, ok, lakes, srcs, [subs EXCEPT ![i] = [region |-> r, sources |-> S]])

UpdateSub(i,r,S,auth,valid,durable) ==
  LET legit == auth="allow" /\ valid /\ durable /\ subs[i].region = r /\ S \subseteq srcs[r] /\ Cardinality(S) <= MaxSources
      ok == auth="allow" /\ valid /\ durable /\ subs[i].region = r /\ S \subseteq srcs[r] /\ Cardinality(S) <= MaxSources
  IN Step("updateSub", r, i, legit, ok, lakes, srcs, [subs EXCEPT ![i] = [region |-> subs[i].region, sources |-> S]])

DeleteSub(i,r,auth,durable) ==
  LET legit == auth="allow" /\ durable /\ subs[i].region = r
      ok == auth="allow" /\ durable /\ subs[i].region = r
  IN Step("deleteSub", r, i, legit, ok, lakes, srcs, [subs EXCEPT ![i] = None])

Next == \/ \E r \in Regions, a \in Auth, d \in BOOLEAN : CreateLake(r,a,d) \/ DeleteLake(r,a,d)
        \/ \E r \in Regions, s \in Sources, a \in Auth, d \in BOOLEAN : Enable(r,s,a,d) \/ Disable(r,s,a,d)
        \/ \E i \in SubIds, r \in Regions, S \in SUBSET Sources, a \in Auth, v, d \in BOOLEAN :
              CreateSub(i,r,S,a,v,d) \/ UpdateSub(i,r,S,a,v,d)
        \/ \E i \in SubIds, r \in Regions, a \in Auth, d \in BOOLEAN : DeleteSub(i,r,a,d)

TypeOK == /\ lakes \subseteq Regions /\ srcs \in [Regions -> SUBSET Sources]
          /\ subs \in [SubIds -> SubValues] /\ permit \in BOOLEAN
FailedWriteFrame == (op # "none" /\ ~permit) => (lakes = pl /\ srcs = ps /\ subs = pb)
SourceNeedsLake == (op = "enable" /\ permit) => at \in pl
SubscriberNeedsLake == (op = "createSub" /\ permit) => at \in pl
SubscriberSourcesEnabled == (op \in {"createSub","updateSub"} /\ permit) => subs[tgt].sources \subseteq ps[subs[tgt].region]
SourceQuota == \A i \in SubIds : Cardinality(subs[i].sources) <= MaxSources
RegionIsolation == op \in {"createSub","updateSub","deleteSub"} =>
                     \A i \in SubIds : pb[i] # subs[i] => (pb[i].region = at \/ subs[i].region = at)
DeleteLakeKeepsSettings == (op = "deleteLake" /\ permit) => (srcs = ps /\ subs = pb)
==============================================================================
