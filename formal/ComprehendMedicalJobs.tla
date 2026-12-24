------------------------- MODULE ComprehendMedicalJobs -------------------------
\* Bounded model of the Amazon Comprehend Medical job lifecycle in
\* internal/aws/catalog/comprehendmedical.go for one job type that needs a
\* clinical model (every type but PHIDetection): two Regions with
\* an endpoint and one without, three client request tokens, two parameter sets
\* and a limit of Max stored jobs per Region.
EXTENDS Naturals, FiniteSets
CONSTANTS Max
VARIABLES jobs, next, last, changed, permit, shown, read
vars == <<jobs, next, last, changed, permit, shown, read>>
Regions == {"east", "west", "tokyo"}
Offered == {"east", "west"}
Tokens == {"k1", "k2", "k3"}
Params == {"p1", "p2"}
StatusSet == {"SUBMITTED", "IN_PROGRESS", "COMPLETED", "PARTIAL_SUCCESS", "FAILED", "STOP_REQUESTED", "STOPPED"}
Results == {"none", "stored", "replay", "refused", "conflict", "limit", "stopRefused", "read"}
Ids == 1..(Max * 2)

Count(r) == Cardinality({j \in jobs : j.region = r})

Init == /\ jobs = {} /\ next = 1 /\ last = "none" /\ changed = FALSE /\ permit = TRUE
        /\ shown = 0 /\ read = "east"

\* Start: the operation and iam:PassRole are authorized, then the Region,
\* the token replay and the limit are checked in one transaction.
Start(r, k, p, allowStart, allowPass) ==
  LET ok == allowStart /\ allowPass /\ r \in Offered
      existing == {j \in jobs : j.region = r /\ j.token = k}
  IN /\ permit' = (allowStart /\ allowPass)
     /\ IF ~ok THEN /\ jobs' = jobs /\ last' = "refused" /\ UNCHANGED next
        ELSE IF existing # {} THEN
             IF \E j \in existing : j.params = p
             THEN /\ jobs' = jobs /\ last' = "replay" /\ UNCHANGED next
             ELSE /\ jobs' = jobs /\ last' = "conflict" /\ UNCHANGED next
        ELSE IF Count(r) >= Max THEN /\ jobs' = jobs /\ last' = "limit" /\ UNCHANGED next
        ELSE /\ jobs' = jobs \cup {[id |-> next, region |-> r, token |-> k, params |-> p, status |-> "FAILED"]}
             /\ next' = next + 1 /\ last' = "stored"
     /\ changed' = (jobs' # jobs)
     /\ shown' = 0 /\ read' = "east"

\* Stop: no job is ever in progress, so every stop is refused.
Stop(r, i) ==
  /\ jobs' = jobs /\ last' = "stopRefused" /\ changed' = (jobs' # jobs)
  /\ shown' = 0 /\ read' = "east"
  /\ UNCHANGED <<next, permit>>

\* Describe: a job is found only in its own Region.
Describe(r, i) ==
  /\ jobs' = jobs /\ last' = "read" /\ changed' = FALSE
  /\ shown' = IF \E j \in jobs : j.id = i /\ j.region = r THEN i ELSE 0
  /\ read' = r
  /\ UNCHANGED <<next, permit>>

Next == \/ \E r \in Regions, k \in Tokens, p \in Params, a, b \in BOOLEAN : Start(r, k, p, a, b)
        \/ \E r \in Regions, i \in Ids : Stop(r, i) \/ Describe(r, i)

TypeOK == /\ \A j \in jobs : j.status \in StatusSet /\ j.region \in Regions
          /\ last \in Results /\ next \in 1..(Max * 2 + 1)
OnlyFailedJobs == \A j \in jobs : j.status = "FAILED"
RefusedStartFrame == last \in {"refused", "conflict", "limit", "stopRefused"} => ~changed
AuthorizedStart == last = "stored" => permit
OfferedRegionsOnly == \A j \in jobs : j.region \in Offered
TokenUnique == \A a, b \in jobs : (a.region = b.region /\ a.token = b.token) => a = b
JobLimit == \A r \in Regions : Count(r) <= Max
RegionIsolation == shown # 0 => \E j \in jobs : j.id = shown /\ j.region = read
=============================================================================
