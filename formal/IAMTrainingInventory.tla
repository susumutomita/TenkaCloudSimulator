---- MODULE IAMTrainingInventory ----
EXTENDS TLC

Teams == {"A", "B"}
Keys == {"incident", "other"}
Users == {"operator", "alternate"}
Statuses == {"active", "inactive"}
OpKinds == {"disable", "restart"}
Operations == [kind : OpKinds, team : Teams, user : Users, key : Keys, allowed : BOOLEAN]

Owner(key) == IF key = "incident" THEN "operator" ELSE "alternate"

VARIABLES inventory, prior, op
vars == <<inventory, prior, op>>
Empty == [t \in Teams |-> [k \in Keys |-> "active"]]

Init ==
  /\ inventory = Empty
  /\ prior = Empty
  /\ op = [kind |-> "restart", team |-> "A", user |-> "operator", key |-> "incident", allowed |-> FALSE]

Step(cmd) ==
  /\ prior' = inventory
  /\ op' = cmd
  /\ inventory' =
       IF cmd.kind = "disable" /\ cmd.allowed /\ cmd.user = Owner(cmd.key)
       THEN [inventory EXCEPT ![cmd.team][cmd.key] = "inactive"]
       ELSE inventory

Next == \E cmd \in Operations : Step(cmd)
Spec == Init /\ [][Next]_vars

TypeOK ==
  /\ inventory \in [Teams -> [Keys -> Statuses]]
  /\ prior \in [Teams -> [Keys -> Statuses]]
  /\ op \in Operations

ExactTarget ==
  \A t \in Teams, k \in Keys :
    (t # op.team \/ k # op.key) => inventory[t][k] = prior[t][k]

AuthorizedOwner ==
  inventory # prior =>
    op.kind = "disable" /\ op.allowed /\ op.user = Owner(op.key)

RetirementMonotonic ==
  \A t \in Teams, k \in Keys :
    prior[t][k] = "inactive" => inventory[t][k] = "inactive"

RestartPreservesInventory == op.kind = "restart" => inventory = prior

====
