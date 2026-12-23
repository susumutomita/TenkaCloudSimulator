------------------------ MODULE WorkspacesInstancesLifecycle ------------------------
(* Amazon WorkSpaces Instances in internal/aws/catalog/workspaces_instances.go:
   a WorkSpace Instance is ALLOCATING, then ALLOCATED; delete makes it
   DEALLOCATING, then DEALLOCATED, and never moves it back; the Region quotas
   on live and allocating instances hold; a volume is associated only with an
   ALLOCATED instance, on a device that instance does not use, and cannot be
   deleted while associated; deleting an instance disassociates its volumes;
   a denied, invalid or failed request changes nothing. permit is the decision
   the specification asks for and ok the one the implementation applies;
   mutants change ok. Tick stands for the engine clock passing the 3-second
   transition, which the implementation evaluates on read. *)
EXTENDS Naturals, FiniteSets
CONSTANTS Insts, Vols, Devs, MaxLive, MaxAlloc
VARIABLES st, exists, att, dev, op, permit, changed, prev
vars == <<st, exists, att, dev, op, permit, changed, prev>>
None == "none"
States == {None, "ALLOCATING", "ALLOCATED", "DEALLOCATING", "DEALLOCATED"}
Rank(s) == CASE s = None -> 0 [] s = "ALLOCATING" -> 1 [] s = "ALLOCATED" -> 2
             [] s = "DEALLOCATING" -> 3 [] s = "DEALLOCATED" -> 4
Live == {i \in Insts : st[i] \in {"ALLOCATING", "ALLOCATED", "DEALLOCATING"}}
Allocating == {i \in Insts : st[i] = "ALLOCATING"}
Used(i, d) == {w \in Vols : att[w] = i /\ dev[w] = d}
Store == <<st, exists, att, dev>>

Init == /\ st = [i \in Insts |-> None] /\ exists = [v \in Vols |-> FALSE]
        /\ att = [v \in Vols |-> None] /\ dev = [v \in Vols |-> None]
        /\ op = "none" /\ permit = TRUE /\ changed = FALSE /\ prev = st

Done(name, guard) == /\ op' = name /\ permit' = guard /\ prev' = st
                     /\ changed' = (<<st', exists', att', dev'>> # Store)

\* CreateWorkspaceInstance: CreateWorkspaceInstance on *, TagResource when
\* tagged, a durable commit and both Region quotas.
Create(i, allow, tagged, tagAllow, durable) ==
  LET guard == allow /\ (~tagged \/ tagAllow) /\ durable /\ st[i] = None
               /\ Cardinality(Live) < MaxLive /\ Cardinality(Allocating) < MaxAlloc
      ok == allow /\ (~tagged \/ tagAllow) /\ durable /\ st[i] = None
            /\ Cardinality(Live) < MaxLive /\ Cardinality(Allocating) < MaxAlloc
  IN /\ st' = IF ok THEN [st EXCEPT ![i] = "ALLOCATING"] ELSE st
     /\ UNCHANGED <<exists, att, dev>>
     /\ Done("create", guard)

\* DeleteWorkspaceInstance: only an ALLOCATING or ALLOCATED instance; its
\* volumes are disassociated in the same transaction.
Delete(i, allow, durable) ==
  LET guard == allow /\ durable /\ st[i] \in {"ALLOCATING", "ALLOCATED"}
      ok == allow /\ durable /\ st[i] \in {"ALLOCATING", "ALLOCATED"}
      detach == ok
  IN /\ st' = IF ok THEN [st EXCEPT ![i] = "DEALLOCATING"] ELSE st
     /\ att' = IF detach THEN [v \in Vols |-> IF att[v] = i THEN None ELSE att[v]] ELSE att
     /\ dev' = IF detach THEN [v \in Vols |-> IF att[v] = i THEN None ELSE dev[v]] ELSE dev
     /\ UNCHANGED exists
     /\ Done("delete", guard)

CreateVolume(v, allow, durable) ==
  LET guard == allow /\ durable /\ ~exists[v]
      ok == allow /\ durable /\ ~exists[v]
  IN /\ exists' = IF ok THEN [exists EXCEPT ![v] = TRUE] ELSE exists
     /\ UNCHANGED <<st, att, dev>>
     /\ Done("createVolume", guard)

DeleteVolume(v, allow, durable) ==
  LET guard == allow /\ durable /\ exists[v] /\ att[v] = None
      ok == allow /\ durable /\ exists[v] /\ att[v] = None
  IN /\ exists' = IF ok THEN [exists EXCEPT ![v] = FALSE] ELSE exists
     /\ UNCHANGED <<st, att, dev>>
     /\ Done("deleteVolume", guard)

\* AssociateVolume: an ALLOCATED instance, an existing volume that is not
\* associated, and a device the instance does not use.
Associate(i, v, d, allow, durable) ==
  LET guard == allow /\ durable /\ st[i] = "ALLOCATED" /\ exists[v] /\ att[v] = None /\ Used(i, d) = {}
      ok == allow /\ durable /\ st[i] = "ALLOCATED" /\ exists[v] /\ att[v] = None /\ Used(i, d) = {}
  IN /\ att' = IF ok THEN [att EXCEPT ![v] = i] ELSE att
     /\ dev' = IF ok THEN [dev EXCEPT ![v] = d] ELSE dev
     /\ UNCHANGED <<st, exists>>
     /\ Done("associate", guard)

Disassociate(i, v, allow, durable) ==
  LET guard == allow /\ durable /\ st[i] = "ALLOCATED" /\ att[v] = i
      ok == allow /\ durable /\ st[i] = "ALLOCATED" /\ att[v] = i
  IN /\ att' = IF ok THEN [att EXCEPT ![v] = None] ELSE att
     /\ dev' = IF ok THEN [dev EXCEPT ![v] = None] ELSE dev
     /\ UNCHANGED <<st, exists>>
     /\ Done("disassociate", guard)

\* The engine clock passes the transition of one instance.
Tick(i) ==
  /\ st[i] \in {"ALLOCATING", "DEALLOCATING"}
  /\ st' = [st EXCEPT ![i] = IF st[i] = "ALLOCATING" THEN "ALLOCATED" ELSE "DEALLOCATED"]
  /\ UNCHANGED <<exists, att, dev>>
  /\ op' = "tick" /\ permit' = TRUE /\ changed' = TRUE /\ prev' = st

Next ==
  \/ \E i \in Insts, a, t, ta, d \in BOOLEAN : Create(i, a, t, ta, d)
  \/ \E i \in Insts, a, d \in BOOLEAN : Delete(i, a, d)
  \/ \E v \in Vols, a, d \in BOOLEAN : CreateVolume(v, a, d) \/ DeleteVolume(v, a, d)
  \/ \E i \in Insts, v \in Vols, x \in Devs, a, d \in BOOLEAN : Associate(i, v, x, a, d)
  \/ \E i \in Insts, v \in Vols, a, d \in BOOLEAN : Disassociate(i, v, a, d)
  \/ \E i \in Insts : Tick(i)

TypeOK == /\ st \in [Insts -> States] /\ exists \in [Vols -> BOOLEAN]
          /\ att \in [Vols -> Insts \cup {None}] /\ dev \in [Vols -> Devs \cup {None}]
          /\ permit \in BOOLEAN /\ changed \in BOOLEAN /\ prev \in [Insts -> States]

\* The provisioning state only moves forward.
Forward == \A i \in Insts : Rank(st[i]) >= Rank(prev[i])

\* The documented quotas on live and allocating instances hold.
QuotaHolds == Cardinality(Live) <= MaxLive /\ Cardinality(Allocating) <= MaxAlloc

\* An associated volume belongs to an ALLOCATED instance, on a device.
AttachedToAllocated == \A v \in Vols : att[v] # None => st[att[v]] = "ALLOCATED" /\ dev[v] # None

\* A device of an instance holds at most one volume.
DeviceUnique == \A v, w \in Vols : v # w /\ att[v] # None /\ att[v] = att[w] => dev[v] # dev[w]

\* A deleted volume is associated with nothing.
DeletedDetached == \A v \in Vols : ~exists[v] => att[v] = None /\ dev[v] = None

\* A request the specification refuses changes nothing.
RefusedFrame == ~permit => ~changed
=============================================================================
