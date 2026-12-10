------------------------- MODULE EntityResolutionMatching -------------------------
EXTENDS Naturals, FiniteSets
VARIABLES schema, wf, stored, attr, grp, born, clock, peer, op, ok, prior
vars == <<schema,wf,stored,attr,grp,born,clock,peer,op,ok,prior>>
Ids == 1..5
Cap == 4
Vals == 0..3
Blank == [e |-> 0, p |-> 0]
Zero == [i \in Ids |-> 0]
Snap == [stored |-> stored, attr |-> attr, grp |-> grp]
Earliest(G) == CHOOSE g \in G : \A h \in G : born[g] <= born[h]
Shares(r,s) == (attr[r].e # 0 /\ attr[r].e = attr[s].e) \/ (attr[r].p # 0 /\ attr[r].p = attr[s].p)

Init == /\ schema=FALSE /\ wf=FALSE /\ stored={} /\ attr=[i \in Ids |-> Blank] /\ grp=Zero
        /\ born=Zero /\ clock=0 /\ peer={} /\ op="none" /\ ok=TRUE
        /\ prior=[stored |-> {}, attr |-> [i \in Ids |-> Blank], grp |-> Zero]

CreateSchema == /\ ~schema /\ schema'=TRUE /\ op'="createSchema" /\ ok'=TRUE /\ prior'=Snap
                /\ UNCHANGED <<wf,stored,attr,grp,born,clock,peer>>
CreateWorkflow == /\ schema /\ ~wf /\ wf'=TRUE /\ op'="createWorkflow" /\ ok'=TRUE /\ prior'=Snap
                  /\ UNCHANGED <<schema,stored,attr,grp,born,clock,peer>>
DeleteWorkflow == /\ wf /\ wf'=FALSE /\ stored'={} /\ attr'=[i \in Ids |-> Blank] /\ grp'=Zero
                  /\ born'=Zero /\ clock'=0 /\ op'="deleteWorkflow" /\ ok'=TRUE /\ prior'=Snap
                  /\ UNCHANGED <<schema,peer>>
DeleteSchema == /\ schema /\ ~wf /\ schema'=FALSE /\ op'="deleteSchema" /\ ok'=TRUE /\ prior'=Snap
                /\ UNCHANGED <<wf,stored,attr,grp,born,clock,peer>>

Submit(i,e,p,allowed) ==
  LET M == {s \in stored : (e # 0 /\ attr[s].e = e) \/ (p # 0 /\ attr[s].p = p)}
      G == {grp[s] : s \in M}
      newg == IF M = {} THEN i ELSE Earliest(G)
  IN /\ prior'=Snap
     /\ IF i \in stored
        THEN /\ op'="resubmit" /\ ok'=TRUE /\ UNCHANGED <<stored,attr,grp,born,clock,peer,schema,wf>>
        ELSE IF allowed /\ wf /\ Cardinality(stored) < Cap
             THEN /\ op'="submit" /\ ok'=TRUE
                  /\ stored'=stored \cup {i}
                  /\ attr'=[attr EXCEPT ![i]=[e |-> e, p |-> p]]
                  /\ grp'=[s \in Ids |-> IF s=i THEN newg ELSE IF s \in stored /\ grp[s] \in G THEN newg ELSE grp[s]]
                  /\ born'=[born EXCEPT ![i]=clock+1] /\ clock'=clock+1
                  /\ UNCHANGED <<schema,wf,peer>>
             ELSE /\ op'="refused" /\ ok'=FALSE /\ UNCHANGED <<stored,attr,grp,born,clock,peer,schema,wf>>

Next == CreateSchema \/ CreateWorkflow \/ DeleteWorkflow \/ DeleteSchema
        \/ (\E i \in Ids, e \in Vals, p \in 0..2, a \in BOOLEAN : (i \in stored \/ i = clock + 1) /\ Submit(i,e,p,a)) \/ UNCHANGED vars

TypeOK == /\ schema \in BOOLEAN /\ wf \in BOOLEAN /\ stored \subseteq Ids /\ clock \in 0..Cardinality(Ids)
          /\ op \in {"none","createSchema","createWorkflow","deleteWorkflow","deleteSchema","submit","resubmit","refused"}
SameKeySameGroup == \A r,s \in stored : (r # s /\ Shares(r,s)) => grp[r] = grp[s]
IsolatedStaysAlone == \A r \in stored : (\A s \in stored \ {r} : ~Shares(r,s)) => grp[r] = r
GroupIsEarliest == \A r \in stored : born[grp[r]] <= born[r]
RefusalFrame == (op = "refused") => Snap = prior
ResubmitFrame == (op = "resubmit") => Snap = prior
RecordCap == Cardinality(stored) <= Cap
NoDanglingSchema == wf => schema
DeleteClears == ~wf => stored = {}
PeerFrame == peer = {}
=============================================================================
