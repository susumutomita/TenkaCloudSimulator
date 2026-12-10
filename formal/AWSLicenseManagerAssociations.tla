------------------- MODULE AWSLicenseManagerAssociations -------------------
\* License Manager associations of one team. Three license configurations in
\* two Regions, three instances and one AMI. An update names one resource, a
\* configuration to remove and one to add (either may be absent), and one
\* outcome: an IAM allow, explicit deny or implicit deny, or a storage failure.
\* It applies all of it or nothing. Only c1 enforces a hard license count.
EXTENDS Naturals, FiniteSets
Configs == {"c1","c2","c3"}
Resources == {"i1","i2","a1","i3"}
Regions == {"r1","r2"}
CfgRegion == [c \in Configs |-> IF c = "c3" THEN "r2" ELSE "r1"]
ResRegion == [r \in Resources |-> IF r = "i3" THEN "r2" ELSE "r1"]
Counting == [c \in Configs |-> IF c = "c2" THEN "vCPU" ELSE "Instance"]
Hard == [c \in Configs |-> c = "c1"]
IsInstance(r) == r # "a1"
MaxPerResource == 1
Outcomes == {"allow","deny","implicit","storageFailure"}
AtMostOne == {{}} \cup {{c} : c \in Configs}
VARIABLES assoc, live, status, count, prior, op, permit, admitted
vars == <<assoc,live,status,count,prior,op,permit,admitted>>

Consumed(c, s) == Cardinality({r \in Resources : <<c,r>> \in s /\ IsInstance(r)})
OnResource(r, s) == Cardinality({c \in Configs : <<c,r>> \in s})

Init == /\ assoc = {} /\ live = Configs /\ status = [c \in Configs |-> "AVAILABLE"]
        /\ count = 1 /\ prior = {} /\ op = "none" /\ permit = FALSE
        /\ admitted = {}

\* The implementation checks each condition below before it commits.
Update(g, r, rem, add, outcome) ==
  LET next == (assoc \ {<<c,r>> : c \in rem}) \cup {<<c,r>> : c \in add}
      valid == /\ rem \cap add = {} /\ rem \cup add # {}
               /\ ResRegion[r] = g
               /\ \A c \in rem : <<c,r>> \in assoc
               /\ \A c \in add : /\ c \in live /\ CfgRegion[c] = g
                                 /\ <<c,r>> \notin assoc /\ status[c] = "AVAILABLE"
                                 /\ (IsInstance(r) => Counting[c] = "Instance")
               /\ OnResource(r, next) <= MaxPerResource
               /\ \A c \in add : (Hard[c] /\ IsInstance(r)) => Consumed(c, next) <= count
      ok == outcome = "allow" /\ valid
  IN /\ prior' = assoc /\ op' = "update"
     /\ permit' = (outcome = "allow" /\ valid)
     /\ assoc' = IF ok THEN next ELSE assoc
     /\ admitted' = IF ok /\ IsInstance(r) THEN {c \in add : Hard[c]} ELSE {}
     /\ UNCHANGED <<live,status,count>>

Delete(c, decision) ==
  LET ok == decision = "allow" /\ c \in live /\ ~\E r \in Resources : <<c,r>> \in assoc
  IN /\ live' = IF ok THEN live \ {c} ELSE live
     /\ prior' = assoc /\ op' = "delete" /\ permit' = ok /\ admitted' = {}
     /\ UNCHANGED <<assoc,status,count>>

Deactivate(c) ==
  LET ok == c \in live /\ ~\E r \in Resources : <<c,r>> \in assoc /\ IsInstance(r)
  IN /\ status' = IF ok THEN [status EXCEPT ![c] = "DISABLED"] ELSE status
     /\ prior' = assoc /\ op' = "deactivate" /\ permit' = ok /\ admitted' = {}
     /\ UNCHANGED <<assoc,live,count>>

\* Lowering an enforced count is accepted; it only blocks new instances.
SetCount(n) ==
  /\ count' = n
  /\ prior' = assoc /\ op' = "count" /\ permit' = TRUE /\ admitted' = {}
  /\ UNCHANGED <<assoc,live,status>>

\* State is durable: a restart changes nothing that a read reports.
Restart == /\ prior' = assoc /\ op' = "restart" /\ permit' = TRUE /\ admitted' = {}
           /\ UNCHANGED <<assoc,live,status,count>>

Next == \/ \E g \in Regions, r \in Resources, rem, add \in AtMostOne, o \in Outcomes :
              Update(g, r, rem, add, o)
        \/ \E c \in Configs, d \in {"allow","deny"} : Delete(c, d)
        \/ \E c \in Configs : Deactivate(c)
        \/ \E n \in {0,1,2} : SetCount(n)
        \/ Restart

TypeOK == /\ assoc \subseteq Configs \X Resources /\ live \subseteq Configs
          /\ op \in {"none","update","delete","deactivate","count","restart"} /\ permit \in BOOLEAN
FailedUpdateFrame == (op = "update" /\ ~permit) => assoc = prior
NoOrphanAssociation == \A c \in Configs, r \in Resources : <<c,r>> \in assoc => c \in live
SameRegion == \A c \in Configs, r \in Resources : <<c,r>> \in assoc => CfgRegion[c] = ResRegion[r]
CountableInstances == \A c \in Configs, r \in Resources : (<<c,r>> \in assoc /\ IsInstance(r)) => Counting[c] = "Instance"
PerResourceQuota == \A r \in Resources : OnResource(r, assoc) <= MaxPerResource
HardLimitAdmission == \A c \in admitted : Consumed(c, assoc) <= count
DisabledServesNoInstance == \A c \in Configs, r \in Resources :
                               (status[c] = "DISABLED" /\ <<c,r>> \in assoc /\ IsInstance(r)) => FALSE
DurableRestart == op = "restart" => assoc = prior
=============================================================================
