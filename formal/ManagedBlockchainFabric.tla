---------------------- MODULE ManagedBlockchainFabric ----------------------
EXTENDS Naturals
VARIABLES net, nodes, priorNet, priorNodes, op, permit, used, peer
vars == <<net,nodes,priorNet,priorNodes,op,permit,used,peer>>
Editions == {"starter","standard"}
Limit(e) == IF e="starter" THEN 2 ELSE 3
Init == /\ net="none" /\ nodes=0 /\ priorNet="none" /\ priorNodes=0 /\ op="none"
        /\ permit=FALSE /\ used=FALSE /\ peer=0

CreateNetwork(e) == /\ net="none" /\ net'=e /\ op'="createNetwork" /\ permit'=TRUE
                    /\ priorNet'=net /\ priorNodes'=nodes
                    /\ UNCHANGED <<nodes,used,peer>>

CreateNode(auth,valid) ==
  LET ok == auth /\ valid /\ nodes < Limit(net)
  IN /\ net # "none" /\ op'="createNode" /\ priorNet'=net /\ priorNodes'=nodes
     /\ permit'=(auth /\ valid /\ nodes < Limit(net))
     /\ nodes'=IF ok THEN nodes+1 ELSE nodes
     /\ used'=IF ok THEN TRUE ELSE used
     /\ UNCHANGED <<net,peer>>

Replay == /\ net # "none" /\ used /\ op'="replay" /\ priorNet'=net /\ priorNodes'=nodes
          /\ permit'=TRUE /\ nodes'=nodes
          /\ UNCHANGED <<net,used,peer>>

DeleteNode == /\ nodes > 0 /\ op'="deleteNode" /\ priorNet'=net /\ priorNodes'=nodes
              /\ permit'=TRUE /\ nodes'=nodes-1
              /\ UNCHANGED <<net,used,peer>>

DeleteMember(auth) ==
  LET ok == auth
  IN /\ net # "none" /\ op'="deleteMember" /\ priorNet'=net /\ priorNodes'=nodes
     /\ permit'=auth
     /\ net'=IF ok THEN "none" ELSE net
     /\ nodes'=IF ok THEN 0 ELSE nodes
     /\ UNCHANGED <<used,peer>>

Next == (\E e \in Editions : CreateNetwork(e))
        \/ (\E a,v \in BOOLEAN : CreateNode(a,v))
        \/ Replay \/ DeleteNode \/ (\E d \in BOOLEAN : DeleteMember(d))
        \/ UNCHANGED vars

TypeOK == /\ net \in Editions \cup {"none"} /\ nodes \in 0..3 /\ permit \in BOOLEAN
          /\ used \in BOOLEAN /\ peer \in {0,1}
NodeLimit == net # "none" => nodes <= Limit(net)
NoOrphans == net = "none" => nodes = 0
FailedWriteFrame == (op # "none" /\ ~permit) => (net = priorNet /\ nodes = priorNodes)
CascadeDelete == (op = "deleteMember" /\ permit) => (net = "none" /\ nodes = 0)
ReplayFrame == op = "replay" => nodes = priorNodes
PeerFrame == peer = 0
=============================================================================
