---------------------------- MODULE NeptuneGraphLifecycle ----------------------------
\* Neptune Analytics graphs and graph snapshots in one Region: the clock-evaluated
\* lifecycle, the documented quotas, deletion protection, point-in-time snapshots,
\* restores, and openCypher writes that need an authorized, running graph.
\* Graph data is abstracted to one of two contents.
EXTENDS Naturals, FiniteSets

CONSTANTS Graphs, Snaps, MaxGraphs, MaxSnapshots

Statuses == {"NONE", "CREATING", "AVAILABLE", "UPDATING", "RESETTING", "SNAPSHOTTING", "STOPPING", "STOPPED", "STARTING"}
Settled == [s \in Statuses |-> IF s = "STOPPING" THEN "STOPPED"
                               ELSE IF s \in {"CREATING", "UPDATING", "RESETTING", "SNAPSHOTTING", "STARTING"} THEN "AVAILABLE" ELSE s]
Queryable == {"AVAILABLE", "SNAPSHOTTING"}
Data == {0, 1}

VARIABLES gstatus, gdata, protect, sstatus, sdata, taken,
          badWrite, badDelete, badTransition, badRestore, deniedChange

core == <<gstatus, gdata, protect, sstatus, sdata>>
ghosts == <<badWrite, badDelete, badTransition, badRestore, deniedChange>>
vars == <<core, taken, ghosts>>

Live == {g \in Graphs : gstatus[g] # "NONE"}
Kept == {s \in Snaps : sstatus[s] # "NONE"}

Init ==
  /\ gstatus = [g \in Graphs |-> "NONE"] /\ gdata = [g \in Graphs |-> 0] /\ protect = [g \in Graphs |-> FALSE]
  /\ sstatus = [s \in Snaps |-> "NONE"] /\ sdata = [s \in Snaps |-> 0] /\ taken = [s \in Snaps |-> 0]
  /\ badWrite = FALSE /\ badDelete = FALSE /\ badTransition = FALSE /\ badRestore = FALSE /\ deniedChange = FALSE

Others == /\ badWrite' = FALSE /\ badDelete' = FALSE /\ badRestore' = FALSE /\ deniedChange' = FALSE
Quiet == Others /\ badTransition' = FALSE

Create(g) ==
  /\ gstatus[g] = "NONE" /\ Cardinality(Live) < MaxGraphs
  /\ \E p \in BOOLEAN : protect' = [protect EXCEPT ![g] = p]
  /\ gstatus' = [gstatus EXCEPT ![g] = "CREATING"] /\ gdata' = [gdata EXCEPT ![g] = 0]
  /\ UNCHANGED <<sstatus, sdata, taken>> /\ Quiet

\* The engine clock passes one asynchronous step.
Settle(g) ==
  /\ Settled[gstatus[g]] # gstatus[g]
  /\ gstatus' = [gstatus EXCEPT ![g] = Settled[gstatus[g]]]
  /\ UNCHANGED <<gdata, protect, sstatus, sdata, taken>> /\ Quiet

Stop(g) ==
  /\ gstatus[g] = "AVAILABLE"
  /\ gstatus' = [gstatus EXCEPT ![g] = "STOPPING"]
  /\ UNCHANGED <<gdata, protect, sstatus, sdata, taken>> /\ Others /\ badTransition' = (gstatus[g] # "AVAILABLE")

Start(g) ==
  /\ gstatus[g] = "STOPPED"
  /\ gstatus' = [gstatus EXCEPT ![g] = "STARTING"]
  /\ UNCHANGED <<gdata, protect, sstatus, sdata, taken>> /\ Others /\ badTransition' = (gstatus[g] # "STOPPED")

Update(g) ==
  /\ gstatus[g] = "AVAILABLE"
  /\ \E p \in BOOLEAN : protect' = [protect EXCEPT ![g] = p]
  /\ \E next \in {"AVAILABLE", "UPDATING"} : gstatus' = [gstatus EXCEPT ![g] = next]
  /\ UNCHANGED <<gdata, sstatus, sdata, taken>> /\ Quiet

Reset(g) ==
  /\ gstatus[g] = "AVAILABLE"
  /\ gstatus' = [gstatus EXCEPT ![g] = "RESETTING"] /\ gdata' = [gdata EXCEPT ![g] = 0]
  /\ UNCHANGED <<protect, sstatus, sdata, taken>> /\ Quiet

\* An openCypher write: allowed by WriteDataViaQuery and run only on a graph with compute.
Write(g) ==
  /\ gstatus[g] # "NONE"
  /\ \E allowed \in BOOLEAN :
       LET ok == allowed /\ gstatus[g] \in Queryable IN
       /\ IF ok THEN gdata' = [gdata EXCEPT ![g] = 1 - gdata[g]] ELSE gdata' = gdata
       /\ sdata' = sdata
       /\ UNCHANGED <<gstatus, protect, sstatus, taken>>
       /\ badWrite' = (gdata' # gdata /\ gstatus[g] \notin Queryable)
       /\ deniedChange' = (~allowed /\ core' # core)
       /\ badDelete' = FALSE /\ badTransition' = FALSE /\ badRestore' = FALSE

Delete(g) ==
  /\ gstatus[g] \in {"AVAILABLE", "STOPPED"}
  /\ \E allowed \in BOOLEAN :
       LET ok == allowed /\ ~protect[g] IN
       /\ gstatus' = IF ok THEN [gstatus EXCEPT ![g] = "NONE"] ELSE gstatus
       /\ UNCHANGED <<gdata, protect, sstatus, sdata, taken>>
       /\ badDelete' = (gstatus'[g] = "NONE" /\ protect[g])
       /\ deniedChange' = (~allowed /\ core' # core)
       /\ badWrite' = FALSE /\ badTransition' = FALSE /\ badRestore' = FALSE

Snapshot(g, s) ==
  /\ gstatus[g] = "AVAILABLE" /\ sstatus[s] = "NONE" /\ Cardinality(Kept) < MaxSnapshots
  /\ sstatus' = [sstatus EXCEPT ![s] = "CREATING"]
  /\ sdata' = [sdata EXCEPT ![s] = gdata[g]] /\ taken' = [taken EXCEPT ![s] = gdata[g]]
  /\ gstatus' = [gstatus EXCEPT ![g] = "SNAPSHOTTING"]
  /\ UNCHANGED <<gdata, protect>> /\ Quiet

SettleSnapshot(s) ==
  /\ sstatus[s] = "CREATING" /\ sstatus' = [sstatus EXCEPT ![s] = "AVAILABLE"]
  /\ UNCHANGED <<gstatus, gdata, protect, sdata, taken>> /\ Quiet

DeleteSnapshot(s) ==
  /\ sstatus[s] = "AVAILABLE" /\ sstatus' = [sstatus EXCEPT ![s] = "NONE"]
  /\ UNCHANGED <<gstatus, gdata, protect, sdata, taken>> /\ Quiet

Restore(s, g) ==
  /\ sstatus[s] = "AVAILABLE" /\ gstatus[g] = "NONE" /\ Cardinality(Live) < MaxGraphs
  /\ gstatus' = [gstatus EXCEPT ![g] = "CREATING"]
  /\ gdata' = [gdata EXCEPT ![g] = sdata[s]]
  /\ \E p \in BOOLEAN : protect' = [protect EXCEPT ![g] = p]
  /\ UNCHANGED <<sstatus, sdata, taken>>
  /\ badRestore' = (gdata'[g] # sdata[s])
  /\ badWrite' = FALSE /\ badDelete' = FALSE /\ badTransition' = FALSE /\ deniedChange' = FALSE

Next ==
  \/ \E g \in Graphs : Create(g) \/ Settle(g) \/ Stop(g) \/ Start(g) \/ Update(g) \/ Reset(g) \/ Write(g) \/ Delete(g)
  \/ \E g \in Graphs, s \in Snaps : Snapshot(g, s) \/ Restore(s, g)
  \/ \E s \in Snaps : SettleSnapshot(s) \/ DeleteSnapshot(s)

TypeOK ==
  /\ gstatus \in [Graphs -> Statuses] /\ gdata \in [Graphs -> Data] /\ protect \in [Graphs -> BOOLEAN]
  /\ sstatus \in [Snaps -> {"NONE", "CREATING", "AVAILABLE"}] /\ sdata \in [Snaps -> Data] /\ taken \in [Snaps -> Data]
  /\ {badWrite, badDelete, badTransition, badRestore, deniedChange} \subseteq BOOLEAN

GraphQuota == Cardinality(Live) <= MaxGraphs
SnapshotQuota == Cardinality(Kept) <= MaxSnapshots
WritesNeedCompute == ~badWrite
ProtectedNotDeleted == ~badDelete
StopStartFollowDocs == ~badTransition
SnapshotIsPointInTime == \A s \in Kept : sdata[s] = taken[s]
RestoreCopiesSnapshot == ~badRestore
DeniedChangesNothing == ~deniedChange
=============================================================================
