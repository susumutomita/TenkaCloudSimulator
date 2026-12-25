---------------------------- MODULE EVSSelfDeployed ----------------------------
(* Amazon EVS environments with vcfVersion SELF_DEPLOYED, in
   internal/aws/catalog/evs_selfdeployed.go and internal/aws/evs_network.go: the
   VLAN subnets of an environment are subnets of the EC2 store that live exactly
   as long as the environment, although participants use the EC2 API on the same
   subnets; a host is only ever recorded as CREATE_FAILED and keeps its
   environment from being deleted. An environment with a VCF version, such as a
   row of an earlier version of the simulator, has neither and never becomes
   CREATED. *)
EXTENDS Naturals, FiniteSets
CONSTANTS Envs, Hosts
VARIABLES mode, subnet, routed, hosts, shown
States == {"absent", "CREATING", "CREATED"}
State(e) == IF mode[e] = "self" THEN "CREATED" ELSE IF mode[e] = "vcf" THEN "CREATING" ELSE "absent"

Init == /\ mode = [e \in Envs |-> "none"] /\ subnet = [e \in Envs |-> FALSE]
        /\ routed = [e \in Envs |-> FALSE] /\ hosts = [e \in Envs |-> {}]
        /\ shown = [e \in Envs |-> "absent"]

\* EC2 may refuse a VLAN subnet (its CIDR block is outside the VPC or taken); the
\* environment is stored in the same transaction, so neither exists then.
Create(e, m, ec2Accepts) ==
  /\ mode[e] = "none" /\ (m = "vcf" \/ ec2Accepts)
  /\ mode' = [mode EXCEPT ![e] = m]
  /\ subnet' = [subnet EXCEPT ![e] = (m = "self")]
  /\ shown' = [shown EXCEPT ![e] = "absent"] /\ UNCHANGED <<routed, hosts>>

\* DeleteEnvironment removes the subnets with the environment. EC2 refuses it for
\* a subnet that is associated with a route table.
Delete(e) ==
  /\ mode[e] # "none" /\ hosts[e] = {} /\ ~routed[e]
  /\ mode' = [mode EXCEPT ![e] = "none"]
  /\ subnet' = [subnet EXCEPT ![e] = FALSE]
  /\ shown' = [shown EXCEPT ![e] = "absent"] /\ UNCHANGED <<routed, hosts>>

\* The EC2 API: a subnet that an environment uses is not deleted.
EC2DeleteSubnet(e) ==
  /\ subnet[e] /\ ~routed[e] /\ mode[e] # "self"
  /\ subnet' = [subnet EXCEPT ![e] = FALSE] /\ UNCHANGED <<mode, routed, hosts, shown>>
EC2Route(e, on) ==
  /\ subnet[e] /\ routed' = [routed EXCEPT ![e] = on] /\ UNCHANGED <<mode, subnet, hosts, shown>>

CreateHost(e, h) ==
  /\ State(e) = "CREATED"
  /\ \A o \in Envs : <<h, "CREATE_FAILED">> \notin hosts[o]
  /\ hosts' = [hosts EXCEPT ![e] = @ \cup {<<h, "CREATE_FAILED">>}]
  /\ UNCHANGED <<mode, subnet, routed, shown>>
DeleteHost(e, h) ==
  /\ hosts' = [hosts EXCEPT ![e] = {x \in @ : x[1] # h}] /\ UNCHANGED <<mode, subnet, routed, shown>>

Read(e) == shown' = [shown EXCEPT ![e] = State(e)] /\ UNCHANGED <<mode, subnet, routed, hosts>>

Next == \E e \in Envs :
  \/ \E m \in {"self", "vcf"}, a \in BOOLEAN : Create(e, m, a)
  \/ Delete(e) \/ EC2DeleteSubnet(e) \/ Read(e)
  \/ \E on \in BOOLEAN : EC2Route(e, on)
  \/ \E h \in Hosts : CreateHost(e, h) \/ DeleteHost(e, h)

TypeOK == /\ mode \in [Envs -> {"none", "self", "vcf"}] /\ shown \in [Envs -> States]
\* The VLAN subnets exist exactly while a self-deployed environment does.
SubnetsLiveWithEnvironment == \A e \in Envs : subnet[e] <=> mode[e] = "self"
\* A route table never keeps an association with a subnet that is gone.
NoDanglingRoute == \A e \in Envs : routed[e] => subnet[e]
\* No host works, and none outlives its environment.
HostsNeverCreated == \A e \in Envs : \A x \in hosts[e] : x[2] = "CREATE_FAILED" /\ mode[e] = "self"
UniqueHostNames == \A h \in Hosts : Cardinality({e \in Envs : \E x \in hosts[e] : x[1] = h}) <= 1
\* A read shows CREATED only while the VLAN subnets exist.
CreatedHasSubnets == \A e \in Envs : shown[e] = "CREATED" => subnet[e]
================================================================================
