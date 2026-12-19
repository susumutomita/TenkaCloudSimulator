--------------------------- MODULE DevOpsGuruInsights ---------------------------
\* Operator-file insights read against the engine clock, per-Region deletion,
\* feedback and resource collection, the new-customer and end-of-support gates.
\* act records each request (kind, Region, insight, IAM decision, clock) apart
\* from the guards that decide its effect, so every invariant observes the
\* guard it is about.
EXTENDS Naturals, FiniteSets
VARIABLES now, file, deleted, feedback, coll, pre, act, shown
vars == <<now, file, deleted, feedback, coll, pre, act, shown>>

Regions == {"east", "tokyo"}
\* i1 starts after the first tick and closes at 2; i3 is ongoing in Tokyo.
Insights == {"i1", "i3"}
Home(i) == IF i = "i3" THEN "tokyo" ELSE "east"
Start(i) == IF i = "i1" THEN 1 ELSE 0
\* 9 stands for an insight without EndTime.
End(i) == IF i = "i1" THEN 2 ELSE 9
Cutoff == 2
EndOfSupport == 3
Kinds == {"stacks", "tags"}
Options == {"none", "useful"}
\* "fault" stands for a storage failure after an allowed decision.
Decisions == {"allow", "deny", "fault"}

State == [deleted |-> deleted, feedback |-> feedback, coll |-> coll]
Visible(i, r) == Home(i) = r /\ now >= Start(i) /\ i \notin deleted
StatusAt(i, t) == IF t >= End(i) THEN "CLOSED" ELSE "ONGOING"
Supported == now < EndOfSupport
Existing == file \/ \E r \in Regions : coll[r] # {}
Record(k, r, i, d) == [kind |-> k, region |-> r, item |-> i, decision |-> d, at |-> now]

Init == /\ now = 0 /\ file \in BOOLEAN /\ deleted = {}
        /\ feedback = [i \in Insights |-> "none"] /\ coll = [r \in Regions |-> {}]
        /\ pre = [deleted |-> {}, feedback |-> [i \in Insights |-> "none"], coll |-> [r \in Regions |-> {}]]
        /\ act = Record("tick", "east", "i1", "allow")
        /\ shown = "none"

Tick == /\ now < EndOfSupport /\ now' = now + 1
        /\ pre' = State /\ act' = Record("tick", "east", "i1", "allow")
        /\ UNCHANGED <<file, deleted, feedback, coll, shown>>

Delete(i, r, d) ==
  LET foundDelete == Home(i) = r /\ now >= Start(i) /\ i \notin deleted
      commitDelete == Supported /\ d = "allow" /\ foundDelete
  IN /\ pre' = State /\ act' = Record("delete", r, i, d)
     /\ deleted' = IF commitDelete THEN deleted \cup {i} ELSE deleted
     /\ feedback' = IF commitDelete THEN [feedback EXCEPT ![i] = "none"] ELSE feedback
     /\ UNCHANGED <<now, file, coll, shown>>

Put(i, r, o, d) ==
  LET foundPut == Home(i) = r /\ now >= Start(i) /\ i \notin deleted
      commitPut == Supported /\ d = "allow" /\ foundPut
  IN /\ o # "none" /\ pre' = State /\ act' = Record("feedback", r, i, d)
     /\ feedback' = IF commitPut THEN [feedback EXCEPT ![i] = o] ELSE feedback
     /\ UNCHANGED <<now, file, deleted, coll, shown>>

Update(r, k, add, d) ==
  LET fits == IF add THEN coll[r] \subseteq {k} ELSE k \in coll[r]
      gate == ~add \/ file \/ now < Cutoff \/ Existing
      commitUpdate == Supported /\ d = "allow" /\ fits /\ gate
  IN /\ pre' = State /\ act' = Record("update", r, "i1", d)
     /\ coll' = IF commitUpdate THEN [coll EXCEPT ![r] = IF add THEN @ \cup {k} ELSE @ \ {k}] ELSE coll
     /\ UNCHANGED <<now, file, deleted, feedback, shown>>

Read(i, r, d) ==
  LET served == Supported /\ d = "allow"
  IN /\ pre' = State /\ act' = Record("read", r, i, d)
     /\ shown' = IF ~served THEN "refused" ELSE IF Visible(i, r) THEN StatusAt(i, now) ELSE "notfound"
     /\ UNCHANGED <<now, file, deleted, feedback, coll>>

Next == \/ Tick
        \/ \E i \in Insights, r \in Regions, d \in Decisions : Delete(i, r, d)
        \/ \E i \in Insights, r \in Regions, o \in Options, d \in Decisions : Put(i, r, o, d)
        \/ \E r \in Regions, k \in Kinds, add \in BOOLEAN, d \in Decisions : Update(r, k, add, d)
        \/ \E i \in Insights, r \in Regions, d \in {"allow", "deny"} : Read(i, r, d)

TypeOK == /\ now \in 0..EndOfSupport /\ file \in BOOLEAN /\ deleted \subseteq Insights
          /\ feedback \in [Insights -> Options] /\ coll \in [Regions -> SUBSET Kinds]
          /\ shown \in {"none", "refused", "notfound", "ONGOING", "CLOSED"}
\* A denied call, or one whose storage fails, changes nothing.
RefusedFrame == (act.kind # "tick" /\ act.decision # "allow") => State = pre
\* A call changes nothing outside its own Region.
RegionFrame == act.kind # "tick" =>
  /\ \A r \in Regions \ {act.region} : coll[r] = pre.coll[r]
  /\ \A i \in Insights : Home(i) # act.region => (feedback[i] = pre.feedback[i] /\ (i \in deleted <=> i \in pre.deleted))
\* A delete or feedback for an insight that is deleted or has not started changes nothing.
NotFoundFrame == (act.kind \in {"delete", "feedback"} /\ ~(act.at >= Start(act.item) /\ act.item \notin pre.deleted)) => State = pre
\* Feedback exists only for an insight that exists and is not deleted.
FeedbackOnLiveInsight == \A i \in Insights : feedback[i] # "none" => (i \notin deleted /\ now >= Start(i))
\* A read reports the status the clock gives at the time of the read, and
\* not-found for a deleted, future or foreign insight.
StatusFromClock == (act.kind = "read" /\ shown \in {"ONGOING", "CLOSED"}) => shown = StatusAt(act.item, act.at)
ReadVisibility == (act.kind = "read" /\ act.decision = "allow" /\ act.at < EndOfSupport) =>
  (shown = "notfound" <=> ~(Home(act.item) = act.region /\ act.at >= Start(act.item) /\ act.item \notin deleted))
\* A Region's collection is stacks or one tag key, never both.
OneKind == \A r \in Regions : Cardinality(coll[r]) <= 1
\* Without the operator file, nobody becomes a customer at or after the cutoff.
NewCustomerGate == (act.kind = "update" /\ ~file /\ act.at >= Cutoff /\ \A r \in Regions : pre.coll[r] = {}) => coll = pre.coll
\* From the end of support every call is refused.
EndOfSupportRefusal == (act.kind # "tick" /\ act.at >= EndOfSupport) => (State = pre /\ (act.kind = "read" => shown = "refused"))
=============================================================================
