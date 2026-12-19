------------------------ MODULE TwinMakerEntityGraph ------------------------
EXTENDS Naturals
\* One workspace in Region "east" holds two component types and two entities;
\* Region "west" holds a peer workspace of the same name. Writes are checked
\* against the stored graph in one transaction and a refused write changes
\* nothing; reads are authorized before anything is disclosed.
Types == {"t1", "t2"}
Entities == {"e1", "e2"}
None == "none"
Root == "root"
Decisions == {"allow", "deny"}
VARIABLES typeOn, abstract, required, entOn, parent, comp, valueSet, peerType, peerEnt, op, permit, changed, peerTouched, shown
graph == <<typeOn, abstract, required, entOn, parent, comp, valueSet>>
peer == <<peerType, peerEnt>>
vars == <<typeOn, abstract, required, entOn, parent, comp, valueSet, peerType, peerEnt, op, permit, changed, peerTouched, shown>>

\* A component is valid when its type exists, is concrete and, when the type
\* requires a value, the entity sets it.
Fits(t, v, ty, ab, rq) == t = None \/ (ty[t] /\ ~ab[t] /\ (rq[t] => v))
Valid(ty, ab, rq) == \A e \in Entities : entOn[e] => Fits(comp[e], valueSet[e], ty, ab, rq)

Init == /\ typeOn = [t \in Types |-> FALSE] /\ abstract = [t \in Types |-> FALSE] /\ required = [t \in Types |-> FALSE]
        /\ entOn = [e \in Entities |-> FALSE] /\ parent = [e \in Entities |-> Root] /\ comp = [e \in Entities |-> None]
        /\ valueSet = [e \in Entities |-> FALSE] /\ peerType = FALSE /\ peerEnt = FALSE
        /\ op = "none" /\ permit = FALSE /\ changed = FALSE /\ peerTouched = FALSE /\ shown = None

Done(name, ok) == /\ op' = name /\ permit' = ok /\ changed' = (graph' # graph \/ peer' # peer)
                  /\ peerTouched' = (peer' # peer) /\ shown' = None

CreateType(t, ab, rq, d) ==
  LET ok == d = "allow" /\ ~typeOn[t]
  IN /\ typeOn' = IF ok THEN [typeOn EXCEPT ![t] = TRUE] ELSE typeOn
     /\ abstract' = IF ok THEN [abstract EXCEPT ![t] = ab] ELSE abstract
     /\ required' = IF ok THEN [required EXCEPT ![t] = rq] ELSE required
     /\ UNCHANGED <<entOn, parent, comp, valueSet, peerType, peerEnt>>
     /\ Done("write", d = "allow" /\ ~typeOn[t])

UpdateType(t, ab, rq, d) ==
  LET na == [abstract EXCEPT ![t] = ab]
      nr == [required EXCEPT ![t] = rq]
      ok == d = "allow" /\ typeOn[t] /\ Valid(typeOn, na, nr)
  IN /\ abstract' = IF ok THEN na ELSE abstract
     /\ required' = IF ok THEN nr ELSE required
     /\ UNCHANGED <<typeOn, entOn, parent, comp, valueSet, peerType, peerEnt>>
     /\ Done("write", ok)

DeleteType(t, d) ==
  LET ok == d = "allow" /\ typeOn[t] /\ \A e \in Entities : ~(entOn[e] /\ comp[e] = t)
  IN /\ typeOn' = IF ok THEN [typeOn EXCEPT ![t] = FALSE] ELSE typeOn
     /\ UNCHANGED <<abstract, required, entOn, parent, comp, valueSet, peerType, peerEnt>>
     /\ Done("write", ok)

CreateEntity(e, p, t, v, d) ==
  LET ok == /\ d = "allow" /\ ~entOn[e] /\ p # e /\ (p = Root \/ entOn[p])
            /\ Fits(t, v, typeOn, abstract, required)
  IN /\ entOn' = IF ok THEN [entOn EXCEPT ![e] = TRUE] ELSE entOn
     /\ parent' = IF ok THEN [parent EXCEPT ![e] = p] ELSE parent
     /\ comp' = IF ok THEN [comp EXCEPT ![e] = t] ELSE comp
     /\ valueSet' = IF ok THEN [valueSet EXCEPT ![e] = v] ELSE valueSet
     /\ UNCHANGED <<typeOn, abstract, required, peerType, peerEnt>>
     /\ Done("write", ok)

\* With two entities, a parent that is the entity's own child would close a cycle.
Reparent(e, p, d) ==
  LET ok == d = "allow" /\ entOn[e] /\ p # e /\ (p = Root \/ (entOn[p] /\ parent[p] # e))
  IN /\ parent' = IF ok THEN [parent EXCEPT ![e] = p] ELSE parent
     /\ UNCHANGED <<typeOn, abstract, required, entOn, comp, valueSet, peerType, peerEnt>>
     /\ Done("write", ok)

DeleteEntity(e, recursive, d) ==
  LET kids == {f \in Entities : entOn[f] /\ parent[f] = e}
      ok == d = "allow" /\ entOn[e] /\ (recursive \/ kids = {})
      gone == {e} \cup kids
  IN /\ entOn' = IF ok THEN [f \in Entities |-> entOn[f] /\ f \notin gone] ELSE entOn
     /\ parent' = IF ok THEN [f \in Entities |-> IF f \in gone THEN Root ELSE parent[f]] ELSE parent
     /\ comp' = IF ok THEN [f \in Entities |-> IF f \in gone THEN None ELSE comp[f]] ELSE comp
     /\ valueSet' = IF ok THEN [f \in Entities |-> valueSet[f] /\ f \notin gone] ELSE valueSet
     /\ UNCHANGED <<typeOn, abstract, required, peerType, peerEnt>>
     /\ Done("write", ok)

PeerWrite == /\ ~peerEnt /\ peerType' = TRUE /\ peerEnt' = TRUE
             /\ UNCHANGED graph /\ op' = "peer" /\ permit' = TRUE /\ changed' = TRUE /\ peerTouched' = TRUE /\ shown' = None

Read(e, d) == /\ shown' = IF d = "allow" /\ entOn[e] THEN comp[e] ELSE "denied"
              /\ op' = "read" /\ permit' = (d = "allow" /\ entOn[e]) /\ changed' = FALSE /\ peerTouched' = FALSE
              /\ UNCHANGED <<typeOn, abstract, required, entOn, parent, comp, valueSet, peerType, peerEnt>>

Next == \/ \E t \in Types, ab, rq \in BOOLEAN, d \in Decisions : CreateType(t, ab, rq, d) \/ UpdateType(t, ab, rq, d)
        \/ \E t \in Types, d \in Decisions : DeleteType(t, d)
        \/ \E e \in Entities, p \in Entities \cup {Root}, t \in Types \cup {None}, v \in BOOLEAN, d \in Decisions : CreateEntity(e, p, t, v, d)
        \/ \E e \in Entities, p \in Entities \cup {Root}, d \in Decisions : Reparent(e, p, d)
        \/ \E e \in Entities, r \in BOOLEAN, d \in Decisions : DeleteEntity(e, r, d)
        \/ \E e \in Entities, d \in Decisions : Read(e, d)
        \/ PeerWrite

TypeOK == /\ parent \in [Entities -> Entities \cup {Root}] /\ comp \in [Entities -> Types \cup {None}]
          /\ entOn \in [Entities -> BOOLEAN] /\ permit \in BOOLEAN /\ changed \in BOOLEAN
RefusedWriteFrame == (op = "write" /\ ~permit) => ~changed
ComponentsValid == \A e \in Entities : (entOn[e] /\ comp[e] # None) =>
                     /\ typeOn[comp[e]] /\ ~abstract[comp[e]] /\ (required[comp[e]] => valueSet[e])
ParentsValid == \A e \in Entities : entOn[e] =>
                  /\ parent[e] # e
                  /\ (parent[e] = Root \/ (entOn[parent[e]] /\ parent[parent[e]] # e))
PeerFrame == op = "write" => ~peerTouched
DeniedRead == (op = "read" /\ ~permit) => shown = "denied"
=============================================================================
