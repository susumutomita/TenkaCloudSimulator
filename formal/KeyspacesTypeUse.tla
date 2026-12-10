-------------------------- MODULE KeyspacesTypeUse --------------------------
EXTENDS Naturals, FiniteSets
\* One keyspace of one Region: its user-defined types, its tables, and which
\* types each table and each type names. Every write is one transaction that
\* either applies completely or leaves the stored state as it was.
VARIABLES types, tables, tuse, puse, prior, permit
vars == <<types,tables,tuse,puse,prior,permit>>
Types == {"t1","t2","t3"}
Tables == {"a","b"}
MaxDepth == 2
MaxChildren == 1
MaxParents == 1
PerTable == 2
PerType == 1

State == [types |-> types, tables |-> tables, tuse |-> tuse, puse |-> puse]
Users(t,use) == {x \in tables : t \in use[x]}
Parents(t) == {p \in types : t \in puse[p]}
RECURSIVE Depth(_,_)
Depth(t,fuel) == IF fuel = 0 THEN MaxDepth + 1
                 ELSE IF puse[t] = {} THEN 1
                 ELSE 1 + (CHOOSE d \in 0..(MaxDepth+1) :
                             /\ \E k \in puse[t] : Depth(k,fuel-1) = d
                             /\ \A k \in puse[t] : Depth(k,fuel-1) <= d)
ChildDepth(kids) == IF kids = {} THEN 0
                    ELSE CHOOSE d \in 0..(MaxDepth+1) :
                           /\ \E k \in kids : Depth(k,Cardinality(Types)) = d
                           /\ \A k \in kids : Depth(k,Cardinality(Types)) <= d

Init == /\ types = {} /\ tables = {} /\ tuse = [x \in Tables |-> {}] /\ puse = [t \in Types |-> {}]
        /\ prior = [types |-> {}, tables |-> {}, tuse |-> [x \in Tables |-> {}], puse |-> [t \in Types |-> {}]]
        /\ permit = TRUE

\* permit records what the request was entitled to; applied is what the
\* transaction does with it.
Commit(allowed,durable,valid,nextTypes,nextTables,nextTuse,nextPuse) ==
  LET applied == allowed /\ durable /\ valid
  IN /\ prior' = State /\ permit' = (allowed /\ durable /\ valid)
     /\ types' = IF applied THEN nextTypes ELSE types
     /\ tables' = IF applied THEN nextTables ELSE tables
     /\ tuse' = IF applied THEN nextTuse ELSE tuse
     /\ puse' = IF applied THEN nextPuse ELSE puse

CreateType(t,kids,allowed,durable) ==
  LET ok == /\ t \notin types
            /\ kids \subseteq types
            /\ Cardinality(kids) <= MaxChildren
            /\ 1 + ChildDepth(kids) <= MaxDepth
            /\ \A k \in kids : Cardinality(Parents(k)) < MaxParents
  IN Commit(allowed, durable, ok, types \cup {t}, tables, tuse, [puse EXCEPT ![t] = kids])

TableUse(x,refs) ==
  /\ refs \subseteq types
  /\ Cardinality(refs) <= PerTable
  /\ \A r \in refs : Cardinality(Users(r,tuse) \ {x}) < PerType

CreateTable(x,refs,allowed,durable) ==
  LET ok == x \notin tables /\ TableUse(x,refs)
  IN Commit(allowed, durable, ok, types, tables \cup {x}, [tuse EXCEPT ![x] = refs], puse)

AddColumns(x,refs,allowed,durable) ==
  LET all == tuse[x] \cup refs
      ok == x \in tables /\ TableUse(x,all)
  IN Commit(allowed, durable, ok, types, tables, [tuse EXCEPT ![x] = all], puse)

DeleteType(t,allowed,durable) ==
  LET ok == /\ t \in types
            /\ Users(t,tuse) = {}
            /\ Parents(t) = {}
  IN Commit(allowed, durable, ok, types \ {t}, tables, tuse, [puse EXCEPT ![t] = {}])

DeleteTable(x,allowed,durable) ==
  Commit(allowed, durable, x \in tables, types, tables \ {x}, [tuse EXCEPT ![x] = {}], puse)

DeleteKeyspace(allowed,durable) ==
  Commit(allowed, durable, TRUE, {}, {}, [x \in Tables |-> {}], [t \in Types |-> {}])

Next == \E allowed,durable \in BOOLEAN :
          \/ \E t \in Types : \E kids \in SUBSET (Types \ {t}) : CreateType(t,kids,allowed,durable)
          \/ \E x \in Tables, refs \in SUBSET Types : CreateTable(x,refs,allowed,durable) \/ AddColumns(x,refs,allowed,durable)
          \/ \E t \in Types : DeleteType(t,allowed,durable)
          \/ \E x \in Tables : DeleteTable(x,allowed,durable)
          \/ DeleteKeyspace(allowed,durable)

TypeOK == /\ types \subseteq Types /\ tables \subseteq Tables /\ permit \in BOOLEAN
          /\ tuse \in [Tables -> SUBSET Types] /\ puse \in [Types -> SUBSET Types]
NoDanglingReference == /\ \A x \in tables : tuse[x] \subseteq types
                       /\ \A t \in types : puse[t] \subseteq types
FreedOnDelete == /\ \A x \in Tables \ tables : tuse[x] = {}
                 /\ \A t \in Types \ types : puse[t] = {}
NestingBound == \A t \in types : Depth(t,Cardinality(Types)) <= MaxDepth
ChildBound == \A t \in types : Cardinality(puse[t]) <= MaxChildren
ParentBound == \A t \in types : Cardinality(Parents(t)) <= MaxParents
TypesPerTableBound == \A x \in tables : Cardinality(tuse[x]) <= PerTable
TablesPerTypeBound == \A t \in types : Cardinality(Users(t,tuse)) <= PerType
FailedWriteFrame == ~permit => State = prior
=============================================================================
