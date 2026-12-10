------------------------- MODULE EC2NativeVPCDeleteReview -------------------------
(* One EC2-managed VPC with one component of each modeled cascade kind, a
   second subnet that another session may add at any time, one load balancer
   that may be placed in its subnet, and one component of another VPC. The
   console reviews, reads again at confirmation, deletes only the reviewed
   components in dependency order through per-resource writes, and finally
   calls the non-cascading DeleteVpc. Security groups and network ACLs have
   no ordering dependency and are abstracted into the subnet kind. *)
EXTENDS Naturals, Sequences

Order == <<"route", "assoc", "table", "gateway", "subnet">>
Base == {"route", "assoc", "table", "gateway", "subnet"}
Target == Base \cup {"extra"}
Universe == Target \cup {"other"}
Phases == {"idle", "reviewed", "running", "stopped", "done"}
Failures == {"none", "changed", "vpc"} \cup Universe
KindOf(c) == IF c \in {"extra", "other"} THEN "subnet" ELSE c
\* A server write is refused while a dependent component or placement remains.
Needs(c) == CASE c = "table" -> {"route", "assoc"}
              [] c = "gateway" -> {"route"}
              [] c \in {"subnet", "extra"} -> {"assoc"}
              [] OTHER -> {}
Refused(c, lb) == KindOf(c) = "subnet" /\ lb
\* The console reads only the selected VPC's own components.
InVpc(S) == S \cap Target

VARIABLES live, vpc, lb, phase, reviewed, reviewBlocked, reviewReadable,
          atStart, pending, deleted, failed, last
vars == <<live, vpc, lb, phase, reviewed, reviewBlocked, reviewReadable,
          atStart, pending, deleted, failed, last>>
console == <<phase, reviewed, reviewBlocked, reviewReadable, atStart, pending, deleted, failed>>

Init ==
  /\ live = Base \cup {"other"} /\ vpc = TRUE /\ lb = FALSE
  /\ phase = "idle" /\ reviewed = {} /\ reviewBlocked = FALSE /\ reviewReadable = FALSE
  /\ atStart = {} /\ pending = {} /\ deleted = {} /\ failed = "none"
  /\ last = [op |-> "init", before |-> Base \cup {"other"}]

\* Another session adds a subnet, places or removes a load balancer.
AddExtra ==
  /\ vpc /\ "extra" \notin live /\ "extra" \notin deleted
  /\ live' = live \cup {"extra"} /\ last' = [op |-> "add", before |-> live]
  /\ UNCHANGED <<vpc, lb>> /\ UNCHANGED console
PlaceLB ==
  /\ ~lb /\ "subnet" \in live /\ lb' = TRUE /\ last' = [op |-> "place", before |-> live]
  /\ UNCHANGED <<live, vpc>> /\ UNCHANGED console
RemoveLB ==
  /\ lb /\ lb' = FALSE /\ last' = [op |-> "unplace", before |-> live]
  /\ UNCHANGED <<live, vpc>> /\ UNCHANGED console

\* DeleteVpc through an SDK: never removes a component.
ApiDeleteVpc(g) ==
  /\ vpc
  /\ vpc' = ~(g /\ live \cap Target = {} /\ ~lb)
  /\ UNCHANGED live
  /\ last' = [op |-> "api", before |-> live]
  /\ UNCHANGED lb /\ UNCHANGED console

Review(readable) ==
  /\ vpc /\ phase \in {"idle", "reviewed", "stopped"}
  /\ phase' = "reviewed" /\ reviewed' = InVpc(live)
  /\ reviewBlocked' = lb /\ reviewReadable' = readable
  /\ atStart' = {} /\ pending' = {} /\ deleted' = {} /\ failed' = "none"
  /\ last' = [op |-> "review", before |-> live]
  /\ UNCHANGED <<live, vpc, lb>>

\* The review must be clean, and a fresh review must match it, including
\* its blockers and unreadable lists, before the first write.
Start(readable) ==
  /\ phase = "reviewed" /\ ~reviewBlocked /\ reviewReadable
  /\ atStart' = InVpc(live) /\ pending' = reviewed
  /\ IF InVpc(live) = reviewed /\ lb = reviewBlocked /\ readable = reviewReadable
     THEN phase' = "running" /\ failed' = "none"
     ELSE phase' = "stopped" /\ failed' = "changed"
  /\ last' = [op |-> "start", before |-> live]
  /\ UNCHANGED <<live, vpc, lb, reviewed, reviewBlocked, reviewReadable, deleted>>

NextIndex == CHOOSE i \in 1..Len(Order):
  /\ \E c \in pending: KindOf(c) = Order[i]
  /\ \A j \in 1..(i - 1): ~\E c \in pending: KindOf(c) = Order[j]
Expected(k) == {c \in pending: KindOf(c) = k}
Fresh(k) == {c \in InVpc(live): KindOf(c) = k}

\* Each phase reads its kind again; a component that was not reviewed, or a
\* reviewed one that is gone, stops the run before that phase writes.
Step(c, g) ==
  /\ phase = "running" /\ pending # {}
  /\ LET k == Order[NextIndex] IN
     IF Fresh(k) # Expected(k)
     THEN /\ phase' = "stopped" /\ failed' = "changed"
          /\ UNCHANGED <<live, pending, deleted>>
     ELSE /\ c \in Fresh(k)
          /\ IF g /\ Needs(c) \cap live = {} /\ ~Refused(c, lb)
             THEN /\ live' = live \ {c} /\ pending' = pending \ {c}
                  /\ deleted' = deleted \cup {c} /\ UNCHANGED <<phase, failed>>
             ELSE /\ phase' = "stopped" /\ failed' = c /\ UNCHANGED <<live, pending, deleted>>
  /\ last' = [op |-> "step", before |-> live]
  /\ UNCHANGED <<vpc, lb, reviewed, reviewBlocked, reviewReadable, atStart>>

FinishVpc(g) ==
  /\ phase = "running" /\ pending = {}
  /\ IF g /\ live \cap Target = {} /\ ~lb
     THEN vpc' = FALSE /\ phase' = "done" /\ UNCHANGED failed
     ELSE vpc' = vpc /\ phase' = "stopped" /\ failed' = "vpc"
  /\ last' = [op |-> "finish", before |-> live]
  /\ UNCHANGED <<live, lb, reviewed, reviewBlocked, reviewReadable, atStart, pending, deleted>>

Next ==
  \/ AddExtra \/ PlaceLB \/ RemoveLB
  \/ \E g \in BOOLEAN: ApiDeleteVpc(g)
  \/ \E r \in BOOLEAN: Review(r)
  \/ \E r \in BOOLEAN: Start(r)
  \/ \E c \in Universe, g \in BOOLEAN: Step(c, g)
  \/ \E g \in BOOLEAN: FinishVpc(g)

TypeOK ==
  /\ live \subseteq Universe /\ vpc \in BOOLEAN /\ lb \in BOOLEAN /\ phase \in Phases
  /\ reviewed \subseteq Universe /\ reviewBlocked \in BOOLEAN /\ reviewReadable \in BOOLEAN
  /\ atStart \subseteq Universe /\ pending \subseteq Universe /\ deleted \subseteq Universe
  /\ failed \in Failures
\* No component of another VPC is ever removed.
OtherFrame == "other" \in live
\* Only reviewed components are deleted by the console.
ReviewedOnly == deleted \subseteq reviewed
\* A write happens only after a clean review that still matched at confirmation.
CleanStart == deleted # {} => ~reviewBlocked /\ reviewReadable /\ atStart = reviewed
\* "Done" means the VPC and all of its components are gone.
DoneMeansGone == phase = "done" => ~vpc /\ live \cap Target = {}
\* A stop reports exactly the removed components and the remaining reviewed ones.
StopReport ==
  phase \in {"running", "stopped", "done"} =>
    /\ deleted \cap live = {} /\ deleted \cap pending = {} /\ deleted \cup pending = reviewed
\* DeleteVpc itself never cascades.
NonCascadingAPI == last.op = "api" => live = last.before
\* The server never leaves a component of a deleted VPC.
VpcDependency == ~vpc => live \cap Target = {}
=====================================================================================
