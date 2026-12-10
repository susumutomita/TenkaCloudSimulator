---------------------- MODULE ManagedBlockchainFabric ----------------------
EXTENDS Naturals
CONSTANTS Regions
VARIABLES net, nodes, op, at, permit, priorNet, priorNodes
vars == <<net,nodes,op,at,permit,priorNet,priorNodes>>
Editions == {"starter","standard"}
Limit(e) == IF e="starter" THEN 2 ELSE 3
Other(r) == CHOOSE s \in Regions : s # r
Init == /\ net=[r \in Regions |-> "none"] /\ nodes=[r \in Regions |-> 0]
        /\ priorNet=net /\ priorNodes=nodes /\ op="none" /\ at=CHOOSE r \in Regions : TRUE
        /\ permit=FALSE

Begin(r,k,p) == /\ op'=k /\ at'=r /\ permit'=p /\ priorNet'=net /\ priorNodes'=nodes

CreateNetwork(r,e) == /\ net[r]="none" /\ Begin(r,"createNetwork",TRUE)
                      /\ net'=[net EXCEPT ![r]=e] /\ UNCHANGED nodes

CreateNode(r,auth,valid) ==
  LET ok == auth /\ valid /\ nodes[r] < Limit(net[r])
  IN /\ net[r] # "none" /\ Begin(r,"createNode",auth /\ valid /\ nodes[r] < Limit(net[r]))
     /\ nodes'=[nodes EXCEPT ![r]=IF ok THEN nodes[r]+1 ELSE nodes[r]]
     /\ UNCHANGED net

DeleteNode(r) == /\ nodes[r] > 0 /\ Begin(r,"deleteNode",TRUE)
                 /\ nodes'=[nodes EXCEPT ![r]=nodes[r]-1] /\ UNCHANGED net

DeleteMember(r,auth) ==
  LET ok == auth
  IN /\ net[r] # "none" /\ Begin(r,"deleteMember",auth)
     /\ net'=[net EXCEPT ![r]=IF ok THEN "none" ELSE net[r]]
     /\ nodes'=[nodes EXCEPT ![r]=IF ok THEN 0 ELSE nodes[r]]

Next == \E r \in Regions :
          (\E e \in Editions : CreateNetwork(r,e))
          \/ (\E a,v \in BOOLEAN : CreateNode(r,a,v))
          \/ DeleteNode(r) \/ (\E d \in BOOLEAN : DeleteMember(r,d))
        \/ UNCHANGED vars

TypeOK == /\ net \in [Regions -> Editions \cup {"none"}] /\ nodes \in [Regions -> 0..3]
          /\ permit \in BOOLEAN /\ at \in Regions
NodeLimit == \A r \in Regions : net[r] # "none" => nodes[r] <= Limit(net[r])
NoOrphans == \A r \in Regions : net[r] = "none" => nodes[r] = 0
FailedWriteFrame == (op # "none" /\ ~permit) => (net = priorNet /\ nodes = priorNodes)
CascadeDelete == (op = "deleteMember" /\ permit) => (net[at] = "none" /\ nodes[at] = 0)
PeerFrame == op # "none" => (net[Other(at)] = priorNet[Other(at)] /\ nodes[Other(at)] = priorNodes[Other(at)])
=============================================================================
