---- MODULE AgentCoreRuntimeLifecycle ----
\* Amazon Bedrock AgentCore Runtime in the simulator: one agent runtime with
\* immutable versions, its DEFAULT endpoint, one other endpoint (prod) and the
\* workload identity created with it. Time is the Settle step; every request
\* is authorized or refused.
EXTENDS Naturals

MaxVersions == 3
Endpoints == {"DEFAULT", "prod"}
NoEndpoint == [present |-> FALSE, target |-> 0, live |-> 0, pending |-> FALSE]

VARIABLES exists, latest, pending, identity, eps, prev, last

state == <<exists, latest, pending, identity, eps>>
vars == <<exists, latest, pending, identity, eps, prev, last>>

Endpoint == [present : BOOLEAN, target : Nat, live : Nat, pending : BOOLEAN]

TypeOK ==
  /\ exists \in BOOLEAN /\ latest \in Nat /\ pending \in BOOLEAN /\ identity \in BOOLEAN
  /\ eps \in [Endpoints -> Endpoint]
  /\ last \in [op : {"init", "create", "settle", "update", "createEndpoint", "moveEndpoint", "deleteEndpoint", "delete"}, allowed : BOOLEAN]

Init ==
  /\ exists = FALSE /\ latest = 0 /\ pending = FALSE /\ identity = FALSE
  /\ eps = [e \in Endpoints |-> NoEndpoint]
  /\ prev = <<FALSE, 0, FALSE, FALSE, [e \in Endpoints |-> NoEndpoint]>>
  /\ last = [op |-> "init", allowed |-> TRUE]

\* A request either applies its change or, when refused, changes nothing.
Request(op, allowed, guard, change) ==
  /\ prev' = state
  /\ last' = [op |-> op, allowed |-> allowed]
  /\ IF allowed /\ guard THEN change ELSE UNCHANGED state

Ready(v) == v >= 1 /\ v <= latest /\ (v < latest \/ ~pending)

Create(a) == Request("create", a, ~exists,
  /\ exists' = TRUE /\ latest' = 1 /\ pending' = TRUE /\ identity' = TRUE
  /\ eps' = [eps EXCEPT !["DEFAULT"] = [present |-> TRUE, target |-> 1, live |-> 0, pending |-> TRUE]])

\* Time passes: every pending runtime version and endpoint becomes READY, and
\* a settled endpoint serves its target version.
Settle ==
  /\ prev' = state
  /\ last' = [op |-> "settle", allowed |-> TRUE]
  /\ pending' = FALSE
  /\ eps' = [e \in Endpoints |-> IF eps[e].pending THEN [eps[e] EXCEPT !.live = eps[e].target, !.pending = FALSE] ELSE eps[e]]
  /\ UNCHANGED <<exists, latest, identity>>

\* An update stores the next version and moves DEFAULT to it.
Update(a) == Request("update", a, exists /\ ~pending /\ latest < MaxVersions /\ ~eps["DEFAULT"].pending,
  /\ latest' = latest + 1 /\ pending' = TRUE
  /\ eps' = [eps EXCEPT !["DEFAULT"] = [eps["DEFAULT"] EXCEPT !.target = latest + 1, !.pending = TRUE]]
  /\ UNCHANGED <<exists, identity>>)

CreateEndpoint(a, v) == Request("createEndpoint", a, exists /\ ~eps["prod"].present /\ Ready(v),
  /\ eps' = [eps EXCEPT !["prod"] = [present |-> TRUE, target |-> v, live |-> 0, pending |-> TRUE]]
  /\ UNCHANGED <<exists, latest, pending, identity>>)

MoveEndpoint(a, v) == Request("moveEndpoint", a, exists /\ eps["prod"].present /\ ~eps["prod"].pending /\ Ready(v),
  /\ eps' = [eps EXCEPT !["prod"] = [eps["prod"] EXCEPT !.target = v, !.pending = TRUE]]
  /\ UNCHANGED <<exists, latest, pending, identity>>)

DeleteEndpoint(a) == Request("deleteEndpoint", a, exists /\ eps["prod"].present /\ ~eps["prod"].pending,
  /\ eps' = [eps EXCEPT !["prod"] = NoEndpoint]
  /\ UNCHANGED <<exists, latest, pending, identity>>)

\* Deleting the runtime removes every version, endpoint and its identity.
Delete(a) == Request("delete", a, exists /\ ~pending,
  /\ exists' = FALSE /\ latest' = 0 /\ pending' = FALSE /\ identity' = FALSE
  /\ eps' = [e \in Endpoints |-> NoEndpoint])

Next ==
  \/ Settle
  \/ \E a \in BOOLEAN : Create(a) \/ Update(a) \/ DeleteEndpoint(a) \/ Delete(a)
  \/ \E a \in BOOLEAN, v \in 1..MaxVersions : CreateEndpoint(a, v) \/ MoveEndpoint(a, v)

DefaultFollowsLatest == exists => eps["DEFAULT"].present /\ eps["DEFAULT"].target = latest

EndpointsOnStoredVersions == \A e \in Endpoints :
  eps[e].present => eps[e].target >= 1 /\ eps[e].target <= latest /\ eps[e].live <= latest

IdentityWithRuntime == identity = exists

NoOrphans == ~exists => latest = 0 /\ \A e \in Endpoints : ~eps[e].present

VersionQuota == latest <= MaxVersions

RefusedFrame == ~last.allowed => state = prev

LiveIsSettledTarget == \A e \in Endpoints :
  eps[e].present /\ ~eps[e].pending => eps[e].live = eps[e].target

====
