--------------------------- MODULE XRayTraceStore ---------------------------
EXTENDS Naturals, FiniteSets
VARIABLES phase, now, store, prior, rules, target, outcome, shown
vars == <<phase,now,store,prior,rules,target,outcome,shown>>
Regions == {"east","tokyo"}
Traces == {"early","late"}
Ids == {"s1","s2"}
Names == {"Default","orders","audit"}
Decisions == {"allow","deny","implicit"}
Born == [early |-> 0, late |-> 2]
Retention == 1
Ahead == 1
SegmentLimit == 1
TraceLimit == 1
RuleLimit == 1
Empty == [i \in Ids |-> "none"]
Blank == [r \in Regions |-> [t \in Traces |-> Empty]]
NoTarget == [region |-> "none", trace |-> "none", id |-> "none", kind |-> "none"]
Held(trace) == {i \in Ids : trace[i] # "none"}
Live(region) == {t \in Traces : Held(region[t]) # {}}
Retained(t, clock) == Born[t] + Retention >= clock
Acceptable(t, clock) == Retained(t, clock) /\ Born[t] <= clock + Ahead
Pruned(region, clock) == [t \in Traces |-> IF Retained(t, clock) THEN region[t] ELSE Empty]
Visible(all, clock) == [r \in Regions |-> Pruned(all[r], clock)]
Fits(region, t, i) == IF Held(region[t]) # {}
                      THEN region[t][i] # "none" \/ Cardinality(Held(region[t])) < SegmentLimit
                      ELSE Cardinality(Live(region)) < TraceLimit

Init == /\ phase = "ready" /\ now = 0 /\ store = Blank /\ prior = Blank
        /\ rules = [r \in Regions |-> {"Default"}]
        /\ target = NoTarget /\ outcome = "none" /\ shown = Empty

Tick == /\ phase = "ready" /\ now < 2 /\ now' = now + 1
        /\ UNCHANGED <<phase,store,prior,rules,target,outcome,shown>>

Put(r,t,i,kind,decision,valid,durable) ==
  LET allowed == decision = "allow"
      sound == valid /\ Acceptable(t, now)
      kept == Pruned(store[r], now)
      written == [kept EXCEPT ![t][i] = kind]
      region == IF Fits(kept, t, i) THEN written ELSE kept
  IN /\ phase = "ready" /\ phase' = "finished" /\ prior' = store
     /\ target' = [region |-> r, trace |-> t, id |-> i, kind |-> kind]
     /\ outcome' = IF decision # "allow" THEN "denied"
                   ELSE IF ~(valid /\ Acceptable(t, now)) THEN "invalid"
                   ELSE IF ~durable THEN "failed"
                   ELSE IF Fits(Pruned(store[r], now), t, i) THEN "stored" ELSE "full"
     /\ store' = IF allowed /\ sound /\ durable THEN [store EXCEPT ![r] = region] ELSE store
     /\ UNCHANGED <<now,rules,shown>>

Read(r,t,decision) ==
  /\ phase = "ready" /\ phase' = "seen"
  /\ target' = [region |-> r, trace |-> t, id |-> "none", kind |-> "none"]
  /\ outcome' = IF decision = "allow" THEN "read" ELSE "denied"
  /\ shown' = IF decision = "allow" /\ Retained(t, now) THEN store[r][t] ELSE Empty
  /\ UNCHANGED <<now,store,prior,rules>>

Reopen == /\ phase \in {"finished","seen"} /\ phase' = "ready" /\ prior' = store
          /\ target' = NoTarget /\ outcome' = "none" /\ shown' = Empty
          /\ UNCHANGED <<now,store,rules>>

CreateRule(r,n) == /\ phase = "ready" /\ n \notin rules[r]
                   /\ Cardinality(rules[r] \ {"Default"}) < RuleLimit
                   /\ rules' = [rules EXCEPT ![r] = @ \cup {n}]
                   /\ UNCHANGED <<phase,now,store,prior,target,outcome,shown>>

DeleteRule(r,n) == /\ phase = "ready" /\ n \in rules[r] /\ n # "Default"
                   /\ rules' = [rules EXCEPT ![r] = @ \ {n}]
                   /\ UNCHANGED <<phase,now,store,prior,target,outcome,shown>>

Next == Tick \/ Reopen
        \/ (\E r \in Regions, t \in Traces, i \in Ids, k \in {"open","done"}, d \in Decisions, v,s \in BOOLEAN : Put(r,t,i,k,d,v,s))
        \/ (\E r \in Regions, t \in Traces, d \in Decisions : Read(r,t,d))
        \/ (\E r \in Regions, n \in Names : CreateRule(r,n) \/ DeleteRule(r,n))
        \/ UNCHANGED vars

TypeOK == /\ phase \in {"ready","finished","seen"} /\ now \in 0..2
          /\ outcome \in {"none","denied","invalid","failed","full","stored","read"}
          /\ \A r \in Regions, t \in Traces, i \in Ids : store[r][t][i] \in {"none","open","done"}
          /\ \A r \in Regions : rules[r] \subseteq Names
RefusedFrame == (phase = "finished" /\ outcome \in {"denied","invalid","failed"}) => store = prior
FullFrame == (phase = "finished" /\ outcome = "full") =>
               /\ Visible(store, now) = Visible(prior, now)
               /\ Pruned(prior[target.region], now)[target.trace][target.id] = "none"
StoredDocument == (phase = "finished" /\ outcome = "stored") =>
               /\ store[target.region][target.trace][target.id] = target.kind
               /\ \A t \in Traces, i \in Ids : (<<t,i>> # <<target.trace,target.id>> /\ Retained(t, now)) =>
                      store[target.region][t][i] = prior[target.region][t][i]
RegionFrame == phase = "finished" => \A r \in Regions : r # target.region => store[r] = prior[r]
SegmentCap == \A r \in Regions, t \in Traces : Cardinality(Held(store[r][t])) <= SegmentLimit
TraceCap == \A r \in Regions : Cardinality(Live(store[r])) <= TraceLimit
NoExpiredRead == (phase = "seen" /\ ~Retained(target.trace, now)) => shown = Empty
PrivateRead == (phase = "seen" /\ outcome = "denied") => shown = Empty
RegionRead == (phase = "seen" /\ outcome = "read" /\ Retained(target.trace, now)) => shown = store[target.region][target.trace]
DefaultRule == \A r \in Regions : "Default" \in rules[r]
RuleCap == \A r \in Regions : Cardinality(rules[r] \ {"Default"}) <= RuleLimit
=============================================================================
