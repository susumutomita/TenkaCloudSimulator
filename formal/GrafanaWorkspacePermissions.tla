--------------------- MODULE GrafanaWorkspacePermissions ---------------------
EXTENDS Naturals, FiniteSets
VARIABLES live, perms, version, prior, op, outcome, permit, sel, role
vars == <<live,perms,version,prior,op,outcome,permit,sel,role>>
Users == {"u1","u2","u3"}
Roles == {"ADMIN","EDITOR"}
None == "none"
Versions == 1..3
Limit == 2
Empty == [u \in Users |-> None]
Held(p) == {u \in Users : p[u] # None}
Snapshot == [live |-> live, perms |-> perms, version |-> version]

Init == /\ live=FALSE /\ perms=Empty /\ version=1 /\ prior=[live |-> FALSE, perms |-> Empty, version |-> 1]
        /\ op="none" /\ outcome="none" /\ permit=FALSE /\ sel={} /\ role="ADMIN"

Record(k,o,p,s,r) == /\ prior'=Snapshot /\ op'=k /\ outcome'=o /\ permit'=p /\ sel'=s /\ role'=r

Create(allowed,durable,v) ==
  LET createOk == allowed /\ durable /\ ~live
  IN /\ live'=(live \/ createOk)
     /\ version'=IF createOk THEN v ELSE version
     /\ perms'=perms
     /\ Record("create", IF createOk THEN "applied" ELSE "refused", allowed /\ durable, {}, role)

Delete(allowed,durable) ==
  LET deleteOk == allowed /\ durable /\ live
  IN /\ live'=(live /\ ~deleteOk)
     /\ perms'=IF deleteOk THEN Empty ELSE perms
     /\ version'=version
     /\ Record("delete", IF deleteOk THEN "applied" ELSE "refused", allowed /\ durable, {}, role)

Configure(allowed,durable,v) ==
  LET configureOk == allowed /\ durable /\ live /\ v >= version
  IN /\ version'=IF configureOk THEN v ELSE version
     /\ UNCHANGED <<live,perms>>
     /\ Record("configure", IF configureOk THEN "applied" ELSE "refused", allowed /\ durable, {}, role)

Add(allowed,durable,s,r) ==
  LET addAdmitted == allowed /\ durable /\ live
      fits == \A u \in s : perms[u] \in {None, r}
      room == Cardinality(Held(perms) \cup s) <= Limit
      addOk == addAdmitted /\ fits /\ room
  IN /\ perms'=IF addOk THEN [u \in Users |-> IF u \in s THEN r ELSE perms[u]] ELSE perms
     /\ UNCHANGED <<live,version>>
     /\ Record("add", IF addOk THEN "applied" ELSE IF addAdmitted THEN "reported" ELSE "refused", allowed /\ durable, s, r)

Revoke(allowed,durable,s,r) ==
  LET revokeAdmitted == allowed /\ durable /\ live
      holds == \A u \in s : perms[u] = r
      revokeOk == revokeAdmitted /\ holds
  IN /\ perms'=IF revokeOk THEN [u \in Users |-> IF u \in s THEN None ELSE perms[u]] ELSE perms
     /\ UNCHANGED <<live,version>>
     /\ Record("revoke", IF revokeOk THEN "applied" ELSE IF revokeAdmitted THEN "reported" ELSE "refused", allowed /\ durable, s, r)

Next == \E a,d \in BOOLEAN :
          \/ (\E v \in Versions : Create(a,d,v) \/ Configure(a,d,v))
          \/ Delete(a,d)
          \/ (\E s \in (SUBSET Users) \ {{}}, r \in Roles : Add(a,d,s,r) \/ Revoke(a,d,s,r))

TypeOK == /\ live \in BOOLEAN /\ permit \in BOOLEAN /\ version \in Versions
          /\ perms \in [Users -> Roles \cup {None}]
          /\ outcome \in {"none","applied","reported","refused"}
FailedWriteFrame == ~permit => Snapshot=prior
OneRoleKept == (op="add") => \A u \in Users : prior.perms[u] # None => perms[u]=prior.perms[u]
InstructionAllOrNothing == outcome # "applied" => perms=prior.perms
EntryLimit == Cardinality(Held(perms)) <= Limit
RevokeHeldOnly == (op="revoke" /\ outcome="applied") => \A u \in sel : prior.perms[u]=role
UpgradeOnly == (op="configure") => version >= prior.version
DeleteClearsPermissions == ~live => perms=Empty
=============================================================================
