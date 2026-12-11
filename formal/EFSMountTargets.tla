--------------------------- MODULE EFSMountTargets ---------------------------
(* Amazon EFS file systems, access points and mount targets of one Region, as
   internal/aws/catalog/efs*.go stores them. Two file systems, three subnets
   (two in one VPC and different zones, one in another VPC and the first
   zone) and two addresses per subnet. Every write records the decision and
   validation it was given, so the invariants observe the guards. *)
EXTENDS Naturals, FiniteSets
FS == {"f1", "f2"}
Subnets == {"s1", "s2", "s3"}
IPs == {1, 2}
Zone == [s \in Subnets |-> IF s = "s2" THEN "b" ELSE "a"]
VPC == [s \in Subnets |-> IF s = "s3" THEN "v2" ELSE "v1"]
Targets == [fs : FS, subnet : Subnets, ip : IPs]
Decisions == {"allow", "deny", "implicit"}
VARIABLES exists, points, mts, phase, decision, valid, prior
vars == <<exists, points, mts, phase, decision, valid, prior>>
state == <<exists, points, mts>>

Init == /\ exists = [f \in FS |-> FALSE] /\ points = [f \in FS |-> FALSE]
        /\ mts = {} /\ phase = "idle" /\ decision = "allow" /\ valid = TRUE
        /\ prior = <<[f \in FS |-> FALSE], [f \in FS |-> FALSE], {}>>

\* One write: record its inputs, then apply it when every guard holds.
Write(d, v, ok, e2, p2, m2) ==
  /\ phase' = "finished" /\ decision' = d /\ valid' = v /\ prior' = state
  /\ IF ok THEN exists' = e2 /\ points' = p2 /\ mts' = m2
     ELSE UNCHANGED <<exists, points, mts>>

Placeable(f, s, ip) ==
  /\ \A m \in mts : m.fs = f => Zone[m.subnet] # Zone[s]
  /\ \A m \in mts : m.fs = f => VPC[m.subnet] = VPC[s]
  /\ \A m \in mts : m.subnet = s => m.ip # ip

CreateFS(f, d) == Write(d, TRUE, d = "allow" /\ ~exists[f], [exists EXCEPT ![f] = TRUE], points, mts)
DeleteFS(f, d) == Write(d, TRUE, d = "allow" /\ exists[f] /\ (\A m \in mts : m.fs # f) /\ ~points[f],
                        [exists EXCEPT ![f] = FALSE], points, mts)
CreateAP(f, d) == Write(d, TRUE, d = "allow" /\ exists[f], exists, [points EXCEPT ![f] = TRUE], mts)
DeleteAP(f, d) == Write(d, TRUE, d = "allow" /\ points[f], exists, [points EXCEPT ![f] = FALSE], mts)
CreateMT(f, s, ip, d, v) ==
  Write(d, v, d = "allow" /\ v /\ exists[f] /\ Placeable(f, s, ip), exists, points,
        mts \cup {[fs |-> f, subnet |-> s, ip |-> ip]})
DeleteMT(m, d) == Write(d, TRUE, d = "allow" /\ m \in mts, exists, points, mts \ {m})

Next == \/ \E f \in FS, d \in Decisions : CreateFS(f, d) \/ DeleteFS(f, d) \/ CreateAP(f, d) \/ DeleteAP(f, d)
        \/ \E f \in FS, s \in Subnets, ip \in IPs, d \in Decisions, v \in BOOLEAN : CreateMT(f, s, ip, d, v)
        \/ \E m \in Targets, d \in Decisions : DeleteMT(m, d)

TypeOK == /\ exists \in [FS -> BOOLEAN] /\ points \in [FS -> BOOLEAN] /\ mts \subseteq Targets
          /\ phase \in {"idle", "finished"} /\ decision \in Decisions /\ valid \in BOOLEAN
OneTargetPerZone == \A a, b \in mts : (a # b /\ a.fs = b.fs) => Zone[a.subnet] # Zone[b.subnet]
OneVPCPerFileSystem == \A a, b \in mts : a.fs = b.fs => VPC[a.subnet] = VPC[b.subnet]
UniqueAddress == \A a, b \in mts : (a # b /\ a.subnet = b.subnet) => a.ip # b.ip
NoOrphans == /\ \A m \in mts : exists[m.fs]
             /\ \A f \in FS : points[f] => exists[f]
AuthorizedChange == (phase = "finished" /\ state # prior) => decision = "allow"
ValidatedChange == (phase = "finished" /\ state # prior) => valid
=============================================================================
