------------------------- MODULE EntityResolutionMatching -------------------------
EXTENDS Naturals, FiniteSets
\* One schema mapping and one rule-based workflow with two rules (by email, by
\* phone). Records are submitted one at a time (GenerateMatchId), read again
\* or added by a matching job that regroups every record, and deleted
\* (BatchDeleteUniqueId), which regroups the rest. grp[r] is the match ID of
\* record r, written as the identifier of the record that founded the group.
VARIABLES schema, wf, stored, attr, grp, born, clock, op, changed, peer
vars == <<schema,wf,stored,attr,grp,born,clock,op,changed,peer>>
Ids == 1..4
Cap == 3
Vals == 0..1
Phones == 0..1
Blank == [e |-> 0, p |-> 0]
Zero == [i \in Ids |-> 0]
SharesIn(r,s,at) == (at[r].e # 0 /\ at[r].e = at[s].e) \/ (at[r].p # 0 /\ at[r].p = at[s].p)
Shares(r,s) == SharesIn(r,s,attr)
First(C,bn) == CHOOSE x \in C : \A y \in C : bn[x] <= bn[y]
RECURSIVE Grow(_,_,_,_)
Grow(S,st,at,n) == IF n = 0 THEN S ELSE Grow(S \cup {t \in st : \E s \in S : SharesIn(s,t,at)}, st, at, n-1)
Comp(r,st,at) == Grow({r}, st, at, Cardinality(Ids))
\* Components are taken in the order of their earliest records. A component
\* keeps the match ID of its earliest record unless an earlier component
\* already took that ID (kept or founded); otherwise its earliest record
\* founds a new ID.
Firsts(st,at,bn) == {First(Comp(x,st,at),bn) : x \in st}
RECURSIVE IdOf(_,_,_,_,_)
IdOf(e,st,at,bn,g) ==
  IF g[e] # 0 /\ \A f \in {x \in Firsts(st,at,bn) : bn[x] < bn[e]} : IdOf(f,st,at,bn,g) # g[e]
  THEN g[e] ELSE e
GroupId(r,st,at,bn,g) == IdOf(First(Comp(r,st,at),bn),st,at,bn,g)
Regroup(st,at,bn,g) == [s \in Ids |-> IF s \in st THEN GroupId(s,st,at,bn,g) ELSE 0]

Init == /\ schema=FALSE /\ wf=FALSE /\ stored={} /\ attr=[i \in Ids |-> Blank] /\ grp=Zero
        /\ born=Zero /\ clock=0 /\ op="none" /\ changed=FALSE /\ peer={}

CreateSchema == /\ ~schema /\ schema'=TRUE /\ op'="createSchema"
                /\ UNCHANGED <<wf,stored,attr,grp,born,clock,peer>>
CreateWorkflow == /\ schema /\ ~wf /\ wf'=TRUE /\ op'="createWorkflow"
                  /\ UNCHANGED <<schema,stored,attr,grp,born,clock,peer>>
DeleteWorkflow == /\ wf /\ wf'=FALSE /\ stored'={} /\ attr'=[i \in Ids |-> Blank] /\ grp'=Zero
                  /\ born'=Zero /\ clock'=0 /\ op'="deleteWorkflow"
                  /\ UNCHANGED <<schema,peer>>
DeleteSchema == /\ schema /\ ~wf /\ schema'=FALSE /\ op'="deleteSchema"
                /\ UNCHANGED <<wf,stored,attr,grp,born,clock,peer>>
Refuse(name) == /\ op'=name /\ UNCHANGED <<stored,attr,grp,born,clock,schema,wf,peer>>

\* GenerateMatchId: the record joins every group it matches; the group that
\* holds the earliest stored record of them keeps its ID.
Submit(i,e,p,allowed) ==
  LET M == {s \in stored : (e # 0 /\ attr[s].e = e) \/ (p # 0 /\ attr[s].p = p)}
      Members == {s \in stored : \E m \in M : grp[s] = grp[m]}
      newg == IF M = {} THEN i ELSE grp[First(Members,born)]
  IN IF i \in stored
     THEN Refuse("resubmit")
     ELSE IF allowed /\ wf /\ Cardinality(stored) < Cap
          THEN /\ op'="submit"
               /\ stored'=stored \cup {i}
               /\ attr'=[attr EXCEPT ![i]=[e |-> e, p |-> p]]
               /\ grp'=[s \in Ids |-> IF s=i \/ s \in Members THEN newg ELSE grp[s]]
               /\ born'=[born EXCEPT ![i]=clock+1] /\ clock'=clock+1
               /\ UNCHANGED <<schema,wf,peer>>
          ELSE Refuse("refused")

\* StartMatchingJob: the table row i is read with attributes (e,p); a stored
\* record takes the table's values. Every record is regrouped. A failed job
\* (denied access, unreadable table, record cap) changes nothing.
Job(i,e,p,ok) ==
  LET st == stored \cup {i}
      at == [attr EXCEPT ![i]=[e |-> e, p |-> p]]
      bn == IF i \in stored THEN born ELSE [born EXCEPT ![i]=clock+1]
  IN IF ok /\ wf /\ Cardinality(st) <= Cap
     THEN /\ op'="job"
          /\ stored'=st /\ attr'=at /\ born'=bn
          /\ clock'=IF i \in stored THEN clock ELSE clock+1
          /\ grp'=Regroup(st,at,bn,grp)
          /\ UNCHANGED <<schema,wf,peer>>
     ELSE Refuse("jobFailed")

\* BatchDeleteUniqueId: the record goes and the rest are regrouped.
Delete(i,allowed) ==
  IF allowed /\ wf /\ i \in stored
  THEN LET st == stored \ {i}
           at == [attr EXCEPT ![i]=Blank]
       IN /\ op'="delete"
          /\ stored'=st /\ attr'=at
          /\ grp'=Regroup(st,at,born,grp)
          /\ UNCHANGED <<schema,wf,born,clock,peer>>
  ELSE Refuse("deleteRefused")

Step == CreateSchema \/ CreateWorkflow \/ DeleteWorkflow \/ DeleteSchema
        \/ (\E i \in Ids, e \in Vals, p \in Phones, a \in BOOLEAN : (i \in stored \/ i = clock + 1) /\ Submit(i,e,p,a))
        \/ (\E i \in Ids, e \in Vals, p \in Phones, a \in BOOLEAN : (i \in stored \/ i = clock + 1) /\ Job(i,e,p,a))
        \/ (\E i \in Ids, a \in BOOLEAN : Delete(i,a))
\* changed records whether a step altered the stored records, their
\* attributes or their groups; the frame properties read it.
Next == (Step /\ changed' = (stored' # stored \/ attr' # attr \/ grp' # grp)) \/ UNCHANGED vars

TypeOK == /\ schema \in BOOLEAN /\ wf \in BOOLEAN /\ changed \in BOOLEAN /\ stored \subseteq Ids /\ clock \in 0..Cardinality(Ids)
          /\ op \in {"none","createSchema","createWorkflow","deleteWorkflow","deleteSchema","submit","resubmit","refused","job","jobFailed","delete","deleteRefused"}
SameKeySameGroup == \A r,s \in stored : (r # s /\ Shares(r,s)) => grp[r] = grp[s]
\* A record shares its group only with records connected to it by shared
\* keys; in particular an isolated record is alone in its group.
IsolatedStaysAlone == \A r,s \in stored : grp[r] = grp[s] => s \in Comp(r,stored,attr)
GroupIsEarliest == \A r \in stored : grp[r] # 0 /\ born[grp[r]] <= born[r]
RefusalFrame == (op \in {"refused","jobFailed","deleteRefused"}) => ~changed
ResubmitFrame == (op = "resubmit") => ~changed
RecordCap == Cardinality(stored) <= Cap
NoDanglingSchema == wf => schema
DeleteClears == ~wf => stored = {}
\* A frame only: no action reads or writes another Region; the Go tests check isolation.
PeerFrame == peer = {}
=============================================================================
