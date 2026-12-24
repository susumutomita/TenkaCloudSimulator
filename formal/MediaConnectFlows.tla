------------------------------ MODULE MediaConnectFlows ------------------------------
(* AWS Elemental MediaConnect flows with their sources and outputs. f1 and
   f3 are flow slots of the request Region; f2 is a flow of a peer Region that owns
   source s3, so no request here may change it. Every mutation is authorized
   first, including the dependent actions the service authorization reference
   lists (AddFlowSources and AddFlowOutputs for CreateFlow, RemoveFlowSource and
   RemoveFlowOutput for DeleteFlow); a refused or invalid request changes
   nothing. No media transport exists, so StartFlow puts a flow in ERROR and
   never in ACTIVE; StopFlow returns it to STANDBY, the only status in which a
   flow can be deleted. *)
EXTENDS Naturals, FiniteSets
Flows == {"f1","f2","f3"}
Sources == {"s1","s2","s3","s4"}
Outputs == {"o1","o2"}
Owners == Flows \cup {"none"}
Decisions == {"allow","deny","implicit"}
Statuses == {"none","STANDBY","ERROR","ACTIVE"}
MaxFlows == 1    \* the documented default quota is 20 per Region
MaxSources == 2  \* documented
MaxOutputs == 1  \* the documented quota is 50
Home == [f \in Flows |-> IF f = "f2" THEN "peer" ELSE "local"]

VARIABLES status, src, out, primary, ok, changed, started
vars == <<status, src, out, primary, ok, changed, started>>
state == <<status, src, out, primary>>

Init == /\ status = [f \in Flows |-> IF Home[f] = "peer" THEN "STANDBY" ELSE "none"]
        /\ src = [s \in Sources |-> IF s = "s3" THEN "f2" ELSE "none"]
        /\ out = [o \in Outputs |-> "none"]
        /\ primary = [f \in Flows |-> "none"]
        /\ ok = TRUE /\ changed = FALSE /\ started = {}

\* Granted is the identity-policy check of the implementation: only an
\* explicit allow without a deny grants an action.
Granted(d) == d = "allow"
\* Commit applies a granted, valid change; anything else leaves the state as
\* it was. ok records what the request should answer: every action it needs
\* (the main one and, when needDep, the dependent ones) must be allowed.
\* checkDep is whether the implementation evaluates the dependent actions.
Commit(d, needDep, dd, checkDep, valid, next) ==
  /\ ok' = (d = "allow" /\ (needDep => dd = "allow") /\ valid)
  /\ IF Granted(d) /\ (checkDep => Granted(dd)) /\ valid THEN next ELSE UNCHANGED state
  /\ changed' = (state' # state)

Local(f) == Home[f] = "local"
Live(f) == status[f] # "none"
SourcesOf(f) == {s \in Sources : src[s] = f}
OutputsOf(f) == {o \in Outputs : out[o] = f}
LocalFlows == {f \in Flows : Local(f) /\ Live(f)}
Kids(f) == SourcesOf(f) \cup OutputsOf(f) # {}

CreateFlow(f, s, o, withOutput, d, dd) ==
  Commit(d, TRUE, dd, TRUE,
    Local(f) /\ ~Live(f) /\ src[s] = "none" /\ (withOutput => out[o] = "none") /\ Cardinality(LocalFlows) < MaxFlows,
    /\ status' = [status EXCEPT ![f] = "STANDBY"]
    /\ src' = [src EXCEPT ![s] = f]
    /\ out' = IF withOutput THEN [out EXCEPT ![o] = f] ELSE out
    /\ UNCHANGED primary)

\* started records the flows whose last accepted request of these two is a
\* start; no other operation changes it.
StartFlow(f, d) ==
  /\ Commit(d, FALSE, d, FALSE, Local(f) /\ status[f] = "STANDBY",
       /\ status' = [status EXCEPT ![f] = "ERROR"]
       /\ UNCHANGED <<src, out, primary>>)
  /\ started' = IF ok' THEN started \cup {f} ELSE started

StopFlow(f, d) ==
  /\ Commit(d, FALSE, d, FALSE, Local(f) /\ status[f] = "ERROR",
       /\ status' = [status EXCEPT ![f] = "STANDBY"]
       /\ UNCHANGED <<src, out, primary>>)
  /\ started' = IF ok' THEN started \ {f} ELSE started

AddSource(f, s, d) ==
  Commit(d, FALSE, d, FALSE, Local(f) /\ Live(f) /\ src[s] = "none" /\ Cardinality(SourcesOf(f)) < MaxSources,
    /\ src' = [src EXCEPT ![s] = f]
    /\ UNCHANGED <<status, out, primary>>)

RemoveSource(f, s, d) ==
  Commit(d, FALSE, d, FALSE, Local(f) /\ Live(f) /\ src[s] = f /\ Cardinality(SourcesOf(f)) > 1 /\ primary[f] # s,
    /\ src' = [src EXCEPT ![s] = "none"]
    /\ UNCHANGED <<status, out, primary>>)

SetPrimary(f, s, d) ==
  Commit(d, FALSE, d, FALSE, Local(f) /\ Live(f) /\ src[s] = f,
    /\ primary' = [primary EXCEPT ![f] = s]
    /\ UNCHANGED <<status, src, out>>)

AddOutput(f, o, d) ==
  Commit(d, FALSE, d, FALSE, Local(f) /\ Live(f) /\ out[o] = "none" /\ Cardinality(OutputsOf(f)) < MaxOutputs,
    /\ out' = [out EXCEPT ![o] = f]
    /\ UNCHANGED <<status, src, primary>>)

RemoveOutput(f, o, d) ==
  Commit(d, FALSE, d, FALSE, Local(f) /\ Live(f) /\ out[o] = f,
    /\ out' = [out EXCEPT ![o] = "none"]
    /\ UNCHANGED <<status, src, primary>>)

DeleteFlow(f, d, dd) ==
  Commit(d, Kids(f), dd, Kids(f), Local(f) /\ Live(f) /\ status[f] = "STANDBY",
    /\ status' = [status EXCEPT ![f] = "none"]
    /\ src' = [s \in Sources |-> IF src[s] = f THEN "none" ELSE src[s]]
    /\ out' = [o \in Outputs |-> IF out[o] = f THEN "none" ELSE out[o]]
    /\ primary' = [primary EXCEPT ![f] = "none"])

Next ==
  \E d \in Decisions, f \in Flows :
    \/ StartFlow(f, d) \/ StopFlow(f, d)
    \/ /\ \/ \E dd \in Decisions, s \in Sources, o \in Outputs, w \in BOOLEAN : CreateFlow(f, s, o, w, d, dd)
          \/ \E s \in Sources : AddSource(f, s, d) \/ RemoveSource(f, s, d) \/ SetPrimary(f, s, d)
          \/ \E o \in Outputs : AddOutput(f, o, d) \/ RemoveOutput(f, o, d)
          \/ \E dd \in Decisions : DeleteFlow(f, d, dd)
       /\ UNCHANGED started

TypeOK == /\ status \in [Flows -> Statuses] /\ src \in [Sources -> Owners] /\ out \in [Outputs -> Owners]
          /\ primary \in [Flows -> Sources \cup {"none"}] /\ ok \in BOOLEAN /\ changed \in BOOLEAN /\ started \subseteq Flows
RefusedChangesNothing == ~ok => ~changed
NeverActive == \A f \in Flows : status[f] # "ACTIVE"
\* A flow that was never started, or was stopped again, is in STANDBY.
NeverStarted == \A f \in Flows \ started : status[f] \in {"none","STANDBY"}
OnlyStoppedFlowsAreDeleted == \A f \in started : Live(f)
ChildrenHaveLiveFlow == /\ \A s \in Sources : src[s] # "none" => Live(src[s])
                        /\ \A o \in Outputs : out[o] # "none" => Live(out[o])
SourceBounds == \A f \in Flows : Live(f) => Cardinality(SourcesOf(f)) \in 1..MaxSources
OutputLimit == \A f \in Flows : Cardinality(OutputsOf(f)) <= MaxOutputs
FlowQuota == Cardinality(LocalFlows) <= MaxFlows
PrimaryIsSource == \A f \in Flows : primary[f] # "none" => src[primary[f]] = f
RegionIsolation == /\ status["f2"] = "STANDBY" /\ SourcesOf("f2") = {"s3"} /\ OutputsOf("f2") = {} /\ primary["f2"] = "none"
=====================================================================================
