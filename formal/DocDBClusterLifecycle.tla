------------------------- MODULE DocDBClusterLifecycle -------------------------
\* Amazon DocumentDB control-plane lifecycle of one tracked docdb cluster in
\* one Region, its instances and its manual cluster snapshots, with a peer
\* Region that requests can name but never reach. The status is a function
\* of the stored transition, its start and the clock; no step writes it.
\* T is the transition length and Auto the stop span after which a stopped
\* cluster starts on its own (seven days in the implementation).
EXTENDS Naturals, FiniteSets

CONSTANTS T, Auto, MaxTime, Cap, Names, Limit

VARIABLES now, exists, st, since, members, snaps, last, peer

vars == <<now, exists, st, since, members, snaps, last, peer>>
store == <<exists, st, since, members, snaps, peer>>

Ops == {"none", "tick", "create", "add", "remove", "stop", "start", "snapshot", "deleteSnapshot", "delete", "deleteFinal", "peerStop"}
NoSnap == MaxTime + 1

\* The implementation's docdbStatus.
Status(s, from, at) ==
  LET e == at - from IN
  CASE s \in {"creating", "starting"} -> IF e < T THEN s ELSE "available"
    [] s = "stopping" -> IF e < T THEN "stopping"
                         ELSE IF e < T + Auto THEN "stopped"
                         ELSE IF e < 2 * T + Auto THEN "starting"
                         ELSE "available"

ClusterStatus == IF exists THEN Status(st, since, now) ELSE "none"
SnapAvailable(n) == snaps[n] # NoSnap /\ now - snaps[n] >= T
Live == {n \in Names : snaps[n] # NoSnap}
StopPhases == {"stopping", "stopped", "starting"}

\* last records each attempt: the operation, whether it changed the store,
\* whether IAM refused it, the documented guard evaluated on the state the
\* attempt saw, and the snapshots it saw.
Record(op, ok, denied, guard, before) ==
  last' = [op |-> op, ok |-> ok, denied |-> denied, guard |-> guard, before |-> before]

Attempt(op, admit, guard, effect) ==
  \E denied \in BOOLEAN :
    LET ok == ~denied /\ admit IN
    /\ IF ok THEN effect ELSE UNCHANGED store
    /\ Record(op, ok, denied, guard, Live)
    /\ UNCHANGED now

\* The documented guards, evaluated on the state an attempt sees.
CreateGuard == ~exists
AddGuard == exists /\ ClusterStatus \notin StopPhases /\ members < Cap
RemoveGuard == members > 0 /\ ClusterStatus \notin StopPhases
StopGuard == ClusterStatus = "available" /\ members > 0
StartGuard == ClusterStatus = "stopped"
SnapGuard(n) == ClusterStatus = "available" /\ snaps[n] = NoSnap /\ Cardinality(Live) < Limit
DeleteSnapGuard(n) == SnapAvailable(n)
DeleteGuard == ClusterStatus = "available" /\ members = 0
FinalGuard(n) == DeleteGuard /\ snaps[n] = NoSnap /\ Cardinality(Live) < Limit

Tick == /\ now < MaxTime /\ now' = now + 1
        /\ last' = [last EXCEPT !.op = "tick"]
        /\ UNCHANGED store

\* Each admission below is the implementation's check, written apart from
\* the documented guard so that a mutant can loosen one without the other.
Create == Attempt("create", ~exists, CreateGuard,
            /\ exists' = TRUE /\ st' = "creating" /\ since' = now
            /\ UNCHANGED <<members, snaps, peer>>)

Add == Attempt("add", members < Cap /\ exists /\ ClusterStatus \notin StopPhases, AddGuard,
         /\ members' = members + 1 /\ UNCHANGED <<exists, st, since, snaps, peer>>)

Remove == Attempt("remove", ClusterStatus \notin StopPhases /\ members > 0, RemoveGuard,
            /\ members' = members - 1 /\ UNCHANGED <<exists, st, since, snaps, peer>>)

Stop == Attempt("stop", members > 0 /\ ClusterStatus = "available", StopGuard,
          /\ st' = "stopping" /\ since' = now /\ UNCHANGED <<exists, members, snaps, peer>>)

Start == Attempt("start", "stopped" = ClusterStatus, StartGuard,
           /\ st' = "starting" /\ since' = now /\ UNCHANGED <<exists, members, snaps, peer>>)

Snapshot(n) == Attempt("snapshot", Cardinality(Live) < Limit /\ snaps[n] = NoSnap /\ "available" = ClusterStatus, SnapGuard(n),
                 /\ snaps' = [snaps EXCEPT ![n] = now] /\ UNCHANGED <<exists, st, since, members, peer>>)

DeleteSnapshot(n) == Attempt("deleteSnapshot", now - snaps[n] >= T /\ snaps[n] # NoSnap, DeleteSnapGuard(n),
                       /\ snaps' = [snaps EXCEPT ![n] = NoSnap] /\ UNCHANGED <<exists, st, since, members, peer>>)

Delete == Attempt("delete", members = 0 /\ "available" = ClusterStatus, DeleteGuard,
            /\ exists' = FALSE /\ UNCHANGED <<st, since, members, snaps, peer>>)

\* The final snapshot and the delete commit together, or neither does.
DeleteFinal(n) == Attempt("deleteFinal", Cardinality(Live) < Limit /\ snaps[n] = NoSnap /\ members = 0 /\ ClusterStatus = "available", FinalGuard(n),
                    /\ exists' = FALSE /\ snaps' = [snaps EXCEPT ![n] = now] /\ UNCHANGED <<st, since, members, peer>>)

\* A request signed for the peer Region names this cluster's identifier and
\* resolves nothing there: the peer Region holds no cluster, so it is never
\* admitted. Admitting it would give the peer Region a stopped cluster.
PeerStop == Attempt("peerStop", peer, peer,
              /\ peer' = TRUE /\ UNCHANGED <<exists, st, since, members, snaps>>)

Init == /\ now = 0 /\ exists = FALSE /\ st = "creating" /\ since = 0 /\ members = 0
        /\ snaps = [n \in Names |-> NoSnap] /\ peer = FALSE
        /\ last = [op |-> "none", ok |-> FALSE, denied |-> FALSE, guard |-> FALSE, before |-> {}]

Next == \/ Tick \/ Create \/ Add \/ Remove \/ Stop \/ Start \/ Delete \/ PeerStop
        \/ \E n \in Names : Snapshot(n) \/ DeleteSnapshot(n) \/ DeleteFinal(n)

TypeOK == /\ now \in 0..MaxTime /\ exists \in BOOLEAN /\ st \in {"creating", "stopping", "starting"}
          /\ since \in 0..MaxTime /\ members \in 0..Cap /\ snaps \in [Names -> 0..NoSnap]
          /\ last.op \in Ops /\ peer \in BOOLEAN

\* Only an allowed attempt whose documented guard held changes the store.
GuardedChange == last.ok => (~last.denied /\ last.guard)
\* An explicit or implicit denial changes nothing.
DeniedFrame == last.denied => ~last.ok
\* The documented quota: a Region never holds more than Limit snapshots.
SnapshotQuota == Cardinality(Live) <= Limit
\* Instances never exceed the per-cluster cap.
InstanceCap == members <= Cap
\* A stopped cluster starts on its own: once the stop span is over it is
\* never reported stopped.
AutoStart == (exists /\ st = "stopping" /\ now - since >= T + Auto) => ClusterStatus \notin {"stopping", "stopped"}
\* A stopped cluster is not left stopped by the clock before its span ends.
StopHolds == (exists /\ st = "stopping" /\ now - since >= T /\ now - since < T + Auto) => ClusterStatus = "stopped"
\* Deleting a cluster keeps every snapshot it had, and a final snapshot is
\* stored exactly when the cluster went away with it.
SnapshotsOutlive == (last.op \in {"delete", "deleteFinal"} /\ last.ok) => (last.before \subseteq Live /\ ~exists)
FinalWithDelete == (last.op = "deleteFinal" /\ last.ok) => Cardinality(Live) = Cardinality(last.before) + 1
\* The peer Region never gains a cluster from these requests.
PeerIsolation == ~peer
=============================================================================
