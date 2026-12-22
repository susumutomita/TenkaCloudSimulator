--------------------- MODULE AWSDelegationPolicy ---------------------
EXTENDS Naturals, FiniteSets
\* Startup admission of one delegation policy, then one routed request.
\* "service" stands for CodeBuild, "operation" for its project group,
\* "stacks" for CloudFormation and "resource" for the types in its stacks,
\* whether the policy names them or not.
VARIABLES permits, feature, implementer, known, stage, routes, exposed, served
vars == <<permits, feature, implementer, known, stage, routes, exposed, served>>
Owners == {"aws", "tenka"}
Decisions == {"service", "operation", "stacks", "resource"}
Unrouted == [d \in Decisions |-> "none"]
Init ==
  /\ permits \in [Decisions -> SUBSET Owners]
  /\ feature \in SUBSET Owners
  /\ implementer \in Owners
  /\ known \in BOOLEAN
  /\ stage = "new" /\ routes = Unrouted /\ exposed = FALSE
  /\ served = <<"none", "none">>

Decided == \A d \in Decisions : Cardinality(permits[d]) = 1
GroupAllowed ==
  \/ permits["operation"] = permits["service"]
  \/ permits["service"] = {"tenka"} /\ permits["operation"] = {"aws"}
StackAllowed == permits["resource"] = permits["stacks"]
FeatureAllowed == feature \subseteq {implementer}
Accepted == known /\ Decided /\ GroupAllowed /\ StackAllowed /\ FeatureAllowed

Pick(set) == IF set = {} THEN "none" ELSE CHOOSE o \in set : TRUE

Start ==
  /\ stage = "new"
  /\ stage' = IF Accepted THEN "open" ELSE "refused"
  /\ routes' = IF Accepted THEN [d \in Decisions |-> Pick(permits[d])] ELSE Unrouted
  /\ exposed' = (Accepted /\ feature # {})
  /\ UNCHANGED <<permits, feature, implementer, known, served>>

Request ==
  /\ stage = "open" /\ served = <<"none", "none">>
  /\ \E d \in Decisions : served' = <<d, routes[d]>>
  /\ UNCHANGED <<permits, feature, implementer, known, stage, routes, exposed>>

Next == Start \/ Request \/ ((stage = "refused" \/ served # <<"none", "none">>) /\ UNCHANGED vars)
TypeOK == /\ stage \in {"new", "refused", "open"} /\ exposed \in BOOLEAN
          /\ routes \in [Decisions -> Owners \cup {"none"}]
OpenDecided == stage = "open" => \A d \in Decisions : Cardinality(permits[d]) = 1
OpenKnown == stage = "open" => known
PermittedOwner == served[1] # "none" => permits[served[1]] = {served[2]}
GroupTogether == stage = "open" /\ routes["service"] = "aws" => routes["operation"] = "aws"
StackOwner == stage = "open" => routes["resource"] = routes["stacks"]
FeatureOptIn == exposed => feature = {implementer}
======================================================================
