---------------- MODULE IAMAccessKeyMetadata ----------------
EXTENDS Naturals, FiniteSets
CONSTANTS Users, Keys, MaxSteps
VARIABLES users, owner, status, steps, last
vars == <<users, owner, status, steps, last>>
Operations == {"CreateUser", "CreateKey", "UpdateKey"}
Statuses == {"Active", "Inactive"}
Count(u) == Cardinality({k \in Keys : owner[k] = u})
Present(u,k) == owner[k] = u
Init ==
  /\ users = {}
  /\ owner = [k \in Keys |-> "Absent"]
  /\ status = [k \in Keys |-> "Absent"]
  /\ steps = 0
  /\ last = [op |-> "None", u |-> "Absent", k |-> "Absent",
             requested |-> "Absent", allowed |-> FALSE, success |-> FALSE,
             beforeUsers |-> users, beforeOwner |-> owner, beforeStatus |-> status]
Admit(op,u,k,a) ==
  /\ a
  /\ CASE op = "CreateUser" -> u \notin users
       [] op = "CreateKey" -> u \in users /\ owner[k] = "Absent" /\ Count(u) < 2
       [] op = "UpdateKey" -> u \in users /\ Present(u,k)
Step(op,u,k,v,a) ==
  /\ steps < MaxSteps
  /\ LET ok == Admit(op,u,k,a) IN
      /\ users' = IF ok /\ op = "CreateUser" THEN users \cup {u} ELSE users
      /\ owner' = IF ok /\ op = "CreateKey" THEN [owner EXCEPT ![k] = u] ELSE owner
      /\ status' = IF ok /\ op = "CreateKey" THEN [status EXCEPT ![k] = "Active"]
                    ELSE IF ok /\ op = "UpdateKey" THEN [status EXCEPT ![k] = v]
                    ELSE status
      /\ last' = [op |-> op, u |-> u, k |-> k, requested |-> v,
                   allowed |-> a, success |-> ok, beforeUsers |-> users,
                   beforeOwner |-> owner, beforeStatus |-> status]
  /\ steps' = steps + 1
Next ==
  (\E op \in Operations, u \in Users, k \in Keys, v \in Statuses, a \in BOOLEAN :
     Step(op,u,k,v,a))
  \/ (steps = MaxSteps /\ UNCHANGED vars)
TypeOK ==
  /\ users \subseteq Users
  /\ owner \in [Keys -> Users \cup {"Absent"}]
  /\ status \in [Keys -> Statuses \cup {"Absent"}]
  /\ steps \in 0..MaxSteps
RefusalPreservesState ==
  ~last.success =>
    <<users,owner,status>> = <<last.beforeUsers,last.beforeOwner,last.beforeStatus>>
AuthorizationRequired == last.success => last.allowed
UpdateOwnKey ==
  last.success /\ last.op = "UpdateKey" =>
    /\ last.beforeOwner[last.k] = last.u
    /\ status[last.k] = last.requested
    /\ owner = last.beforeOwner
    /\ \A k \in Keys \ {last.k} : status[k] = last.beforeStatus[k]
UserKeyQuota == \A u \in Users : Count(u) <= 2
OwnedKeyState ==
  \A k \in Keys :
    IF owner[k] = "Absent" THEN status[k] = "Absent"
    ELSE owner[k] \in users /\ status[k] \in Statuses
============================================================
