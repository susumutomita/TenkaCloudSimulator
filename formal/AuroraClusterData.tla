---- MODULE AuroraClusterData ----
\* Finite model of the simulator's Amazon Aurora DB clusters (rds model) and
\* the local SQL subset of the RDS Data API (rds-data model): lifecycle
\* evaluated against a clock, writer instances, DB cluster snapshots,
\* authorization before mutation, atomic refusals, data removed with its
\* cluster, records of an earlier release and Region isolation. It abstracts
\* the HTTP wire, SQLite, the SQL grammar and the console.
EXTENDS Naturals

Regions == {"r1", "r2"}
MaxInst == 1
MaxRows == 1
Statuses == {"none", "creating", "available"}
Ops == {"init", "create", "tick", "add", "remove", "delete", "snapshot", "unsnap", "sql"}
Stmts == {"create", "insert", "duplicate", "drop"}

Empty == [cluster |-> "none", legacy |-> FALSE, inst |-> 0, ready |-> FALSE, endpoint |-> FALSE,
          table |-> FALSE, rows |-> 0, snap |-> "none"]
Legacy == [Empty EXCEPT !.cluster = "creating", !.legacy = TRUE, !.endpoint = TRUE]

VARIABLES st, before, last
vars == <<st, before, last>>

States == [cluster: Statuses, legacy: BOOLEAN, inst: 0..(MaxInst + 1), ready: BOOLEAN, endpoint: BOOLEAN,
           table: BOOLEAN, rows: 0..MaxRows, snap: Statuses]

\* Every request is authorized before any state is read or written.
Gate(allow, cond) == allow /\ cond

Apply(r, op, allow, ok, new) ==
    /\ before' = st
    /\ last' = [op |-> op, r |-> r, allow |-> allow, ok |-> ok]
    /\ st' = IF ok THEN [st EXCEPT ![r] = new] ELSE st

Init ==
    /\ st \in [Regions -> {Empty, Legacy}]
    /\ before = st
    /\ last = [op |-> "init", r |-> "r1", allow |-> TRUE, ok |-> TRUE]

Create(r, allow, ep) ==
    LET s == st[r] IN
    Apply(r, "create", allow, Gate(allow, s.cluster = "none"),
          [Empty EXCEPT !.cluster = "creating", !.endpoint = ep, !.snap = s.snap])

\* The engine clock: tracked records leave creating; a record of an earlier release never does.
Tick(r) ==
    LET s == st[r] IN
    Apply(r, "tick", TRUE, TRUE,
          [s EXCEPT !.cluster = IF s.cluster = "creating" /\ ~s.legacy THEN "available" ELSE s.cluster,
                    !.ready = s.inst > 0,
                    !.snap = IF s.snap = "creating" THEN "available" ELSE s.snap])

AddInstance(r, allow) ==
    LET s == st[r] IN
    Apply(r, "add", allow, Gate(allow, s.cluster # "none" /\ ~s.legacy /\ s.inst < MaxInst),
          [s EXCEPT !.inst = s.inst + 1, !.ready = s.inst > 0 /\ s.ready])

RemoveInstance(r, allow) ==
    LET s == st[r] IN
    Apply(r, "remove", allow, Gate(allow, s.inst > 0),
          [s EXCEPT !.inst = s.inst - 1, !.ready = s.inst > 1 /\ s.ready])

DeleteCluster(r, allow) ==
    LET s == st[r] IN
    Apply(r, "delete", allow, Gate(allow, s.cluster # "none" /\ (s.legacy \/ s.inst = 0)),
          [Empty EXCEPT !.snap = s.snap])

Snapshot(r, allow) ==
    LET s == st[r] IN
    Apply(r, "snapshot", allow, Gate(allow, s.cluster = "available" /\ ~s.legacy /\ s.snap = "none"),
          [s EXCEPT !.snap = "creating"])

DeleteSnapshot(r, allow) ==
    LET s == st[r] IN
    Apply(r, "unsnap", allow, Gate(allow, s.snap = "available"), [s EXCEPT !.snap = "none"])

Valid(s, stmt) ==
    CASE stmt = "create" -> ~s.table
      [] stmt = "insert" -> s.table /\ s.rows < MaxRows
      [] stmt = "drop" -> s.table
      [] OTHER -> FALSE

After(s, stmt) ==
    CASE stmt = "create" -> [s EXCEPT !.table = TRUE]
      [] stmt = "insert" -> [s EXCEPT !.rows = s.rows + 1]
      [] stmt = "drop" -> [s EXCEPT !.table = FALSE, !.rows = 0]
      [] OTHER -> [s EXCEPT !.rows = s.rows + 1]

Sql(r, allow, stmt) ==
    LET s == st[r] IN
    Apply(r, "sql", allow,
          Gate(allow, s.cluster = "available" /\ ~s.legacy /\ s.endpoint /\ s.inst > 0 /\ s.ready /\ Valid(s, stmt)),
          After(s, stmt))

Next ==
    \E r \in Regions, allow \in BOOLEAN :
        \/ \E ep \in BOOLEAN : Create(r, allow, ep)
        \/ Tick(r)
        \/ AddInstance(r, allow)
        \/ RemoveInstance(r, allow)
        \/ DeleteCluster(r, allow)
        \/ Snapshot(r, allow)
        \/ DeleteSnapshot(r, allow)
        \/ \E stmt \in Stmts : Sql(r, allow, stmt)

TypeOK ==
    /\ st \in [Regions -> States]
    /\ before \in [Regions -> States]
    /\ last \in [op: Ops, r: Regions, allow: BOOLEAN, ok: BOOLEAN]

\* A denied request never succeeds.
AuthorizationGate == last.ok => last.allow
\* A refused request (denied, invalid or failed statement) changes nothing.
RefusalFrame == ~last.ok => st = before
\* A request changes only its own Region.
PeerFrame == \A q \in Regions : q # last.r => st[q] = before[q]
\* SQL runs only on an available tracked cluster with the Data API enabled and a ready writer.
DataGate == last.ok /\ last.op = "sql" =>
    LET b == before[last.r] IN b.cluster = "available" /\ ~b.legacy /\ b.endpoint /\ b.inst > 0 /\ b.ready
\* A tracked cluster is deleted only without instances.
DeleteGate == last.ok /\ last.op = "delete" => before[last.r].inst = 0 \/ before[last.r].legacy
\* No SQL data outlives its cluster.
DataWithCluster == \A r \in Regions : st[r].cluster = "none" => ~st[r].table /\ st[r].rows = 0
\* A snapshot is taken only of an available tracked cluster.
SnapshotGate == last.ok /\ last.op = "snapshot" => before[last.r].cluster = "available" /\ ~before[last.r].legacy
\* A record of an earlier release is never promoted.
LegacyStays == \A r \in Regions : st[r].legacy => st[r].cluster = "creating"
\* A cluster holds at most its documented number of instances.
InstanceBound == \A r \in Regions : st[r].inst <= MaxInst
====
