------------------------ MODULE GCPServiceOperations ------------------------
(* What the Google Cloud services with their own store share beyond the       *)
(* resource rules of CatalogResourceLifecycle: permission before existence,  *)
(* the frame of a refusal and the separation of two databases are there.     *)
(* Here one team database holds resources of four kinds, as generations of   *)
(* one name:                                                                 *)
(*  "stored" ends its create operation at once (Bigtable, Media CDN);        *)
(*  "waits"  needs something that the simulator does not have, so its create *)
(*           operation waits (Cloud SQL, Managed Lustre);                    *)
(*  "job"    is work that a worker runs later (Batch, Dataflow). Its         *)
(*           deletion stands for a cancellation too;                         *)
(*  "import" reads a file outside every transaction and ends its operation   *)
(*           with the answer (Earth Engine). A file that cannot be used       *)
(*           leaves a failed operation and no resource.                      *)
(* A transaction has two writes. Nothing of it is in the database before the *)
(* commit, and a refusal, a failure or a stop drops it.                      *)
EXTENDS Naturals, FiniteSets
CONSTANTS None, MaxRequests, MaxStops, MaxRuns
IDs == 1..2
Kinds == {"stored", "waits", "job"} \* what one request creates
Database == [kind : [IDs -> Kinds \cup {"import", None}],
             row : [IDs -> {"absent", "live", "deleting", "gone", "failed"}],
             create : [IDs -> {"none", "waiting", "done", "withdrawn", "failed"}],
             remove : [IDs -> {"none", "waiting", "done"}],
             work : [IDs -> {"none", "pending", "running", "done", "failed", "cancelled"}],
             result : [IDs -> 0..2]]
VARIABLES db, tx, reading, guest, ran, before, outcome, requests, stops, runs
vars == <<db, tx, reading, guest, ran, before, outcome, requests, stops, runs>>
Empty == [kind |-> [i \in IDs |-> None], row |-> [i \in IDs |-> "absent"],
          create |-> [i \in IDs |-> "none"], remove |-> [i \in IDs |-> "none"],
          work |-> [i \in IDs |-> "none"], result |-> [i \in IDs |-> 0]]
Init == /\ db = Empty /\ tx = None /\ reading = FALSE /\ guest = None /\ ran = {}
        /\ before = Empty /\ outcome = "init"
        /\ requests = 0 /\ stops = 0 /\ runs = 0

\* The two writes of a transaction.
First(d, verb, id, kind) ==
  CASE verb = "create" -> [d EXCEPT !.kind[id] = kind, !.row[id] = "live"]
    [] verb = "fail" -> [d EXCEPT !.kind[id] = kind, !.row[id] = "failed"] (* no resource *)
    [] verb = "delete" -> [d EXCEPT !.row[id] = IF d.work[id] = "running" THEN "deleting" ELSE "gone"]
    [] verb = "finish" -> IF d.row[id] = "deleting" THEN [d EXCEPT !.row[id] = "gone"]
                          ELSE [d EXCEPT !.result[id] = @ + 1]
Second(d, verb, id) ==
  CASE verb = "create" /\ d.kind[id] = "stored" -> [d EXCEPT !.create[id] = "done"]
    [] verb = "create" /\ d.kind[id] = "import" -> [d EXCEPT !.create[id] = "done"] (* with the resource *)
    [] verb = "fail" -> [d EXCEPT !.create[id] = "failed"]
    [] verb = "create" /\ d.kind[id] = "waits" -> [d EXCEPT !.create[id] = "waiting"]
    [] verb = "create" /\ d.kind[id] = "job" -> [d EXCEPT !.work[id] = "pending"]
    [] verb = "delete" ->
         [d EXCEPT !.remove[id] = IF d.row[id] = "deleting" THEN "waiting" ELSE "done",
                   !.create[id] = IF @ = "waiting" THEN "withdrawn" ELSE @,
                   !.work[id] = IF @ = "pending" THEN "cancelled" ELSE @]
    [] verb = "finish" -> IF d.row[id] = "gone" THEN [d EXCEPT !.work[id] = "cancelled", !.remove[id] = "done"]
                          ELSE [d EXCEPT !.work[id] = "done"]

\* The database has one connection, so one transaction is open at a time.
Open(verb, id, kind) ==
  /\ tx = None
  /\ tx' = [verb |-> verb, id |-> id, db |-> First(db, verb, id, kind)]
  /\ before' = db /\ outcome' = "open"
  /\ db' = db (* nothing is visible before the commit *)
Free == \A i \in IDs : db.row[i] \notin {"live", "deleting"}
New(id) == db.row[id] = "absent" /\ \A j \in IDs : j < id => db.row[j] # "absent"
Create(kind) ==
  /\ requests < MaxRequests /\ requests' = requests + 1
  /\ Free /\ \E i \in IDs : New(i) /\ Open("create", i, kind)
  /\ UNCHANGED <<reading, guest, ran, stops, runs>>
\* An import checks the name, reads the file while others may write, and checks
\* the name again in the transaction of its result.
Read ==
  /\ requests < MaxRequests /\ requests' = requests + 1
  /\ tx = None /\ Free /\ ~reading /\ reading' = TRUE
  /\ UNCHANGED <<db, tx, guest, ran, before, outcome, stops, runs>>
Import(verb) ==
  /\ tx = None /\ reading /\ reading' = FALSE
  /\ IF Free (* checked again *)
     THEN \E i \in IDs : New(i) /\ Open(verb, i, "import")
     ELSE before' = db /\ outcome' = "refused" /\ UNCHANGED <<db, tx>>
  /\ UNCHANGED <<guest, ran, requests, stops, runs>>
Delete(id) ==
  /\ requests < MaxRequests /\ requests' = requests + 1
  /\ db.row[id] = "live"
  /\ Open("delete", id, None)
  /\ UNCHANGED <<reading, guest, ran, stops, runs>>
\* The commit of a finished run may succeed without the worker learning it.
Commit(known) ==
  /\ tx # None /\ tx' = None /\ outcome' = "accepted"
  /\ db' = Second(tx.db, tx.verb, tx.id)
  /\ guest' = IF tx.verb = "finish" /\ known THEN None ELSE guest
  /\ UNCHANGED <<reading, ran, before, requests, stops, runs>>
\* A check of the second write refuses, the storage fails or the caller left.
Rollback ==
  /\ tx # None /\ tx' = None /\ outcome' = "refused"
  /\ db' = db (* rollback *)
  /\ UNCHANGED <<reading, guest, ran, before, requests, stops, runs>>

\* The worker. Its run is only in memory, outside every transaction.
Take(id) ==
  /\ tx = None /\ guest = None /\ runs < MaxRuns /\ runs' = runs + 1
  /\ db.work[id] \in {"pending"} (* what is left to run *)
  /\ db' = [db EXCEPT !.work[id] = "running"]
  /\ guest' = id /\ outcome' = "worker"
  /\ UNCHANGED <<tx, reading, ran, before, requests, stops>>
Compute ==
  /\ guest # None /\ guest \notin ran /\ ran' = ran \cup {guest}
  /\ db' = db (* a run writes nothing *)
  /\ UNCHANGED <<tx, reading, guest, before, outcome, requests, stops, runs>>
Finish ==
  /\ guest # None /\ guest \in ran
  /\ db.work[guest] = "running" (* the end is not recorded yet *)
  /\ Open("finish", guest, None)
  /\ UNCHANGED <<reading, guest, ran, requests, stops, runs>>
Fail ==
  /\ tx = None /\ guest # None /\ db.work[guest] = "running" /\ db.row[guest] = "live"
  /\ db' = [db EXCEPT !.work[guest] = "failed"]
  /\ guest' = None /\ outcome' = "worker"
  /\ UNCHANGED <<tx, reading, ran, before, requests, stops, runs>>
Forget == /\ guest # None /\ db.work[guest] # "running" /\ guest' = None
          /\ UNCHANGED <<db, tx, reading, ran, before, outcome, requests, stops, runs>>
\* The process stops at any point and starts again with the same database.
Stop ==
  /\ stops < MaxStops /\ stops' = stops + 1
  /\ tx' = None /\ reading' = FALSE /\ guest' = None /\ outcome' = "stopped" /\ ran' = {}
  /\ db' = db (* a stop *)
  /\ UNCHANGED <<before, requests, runs>>
\* A running job without a run was interrupted: Dataflow and a Batch task with
\* a retry left run again, another Batch task has failed.
Recover(id) ==
  /\ tx = None /\ guest = None /\ db.work[id] = "running" /\ db.row[id] = "live"
  /\ \E end \in {"pending", "failed"} : db' = [db EXCEPT !.work[id] = end]
  /\ outcome' = "worker"
  /\ UNCHANGED <<tx, reading, guest, ran, before, requests, stops, runs>>
EndWithdrawn(id) ==
  /\ guest \in {None, id} /\ db.work[id] = "running" /\ db.row[id] = "deleting"
  /\ Open("finish", id, None)
  /\ UNCHANGED <<reading, guest, ran, requests, stops, runs>>
Next == \/ \E kind \in Kinds : Create(kind)
        \/ Read \/ \E verb \in {"create", "fail"} : Import(verb)
        \/ \E id \in IDs : Delete(id) \/ Take(id) \/ Recover(id) \/ EndWithdrawn(id)
        \/ \E known \in BOOLEAN : Commit(known)
        \/ Rollback \/ Compute \/ Finish \/ Fail \/ Forget \/ Stop

TypeOK == /\ db \in Database /\ reading \in BOOLEAN /\ guest \in IDs \cup {None} /\ ran \subseteq IDs
          /\ outcome \in {"init", "open", "accepted", "refused", "worker", "stopped"}
OneResource == Cardinality({i \in IDs : db.row[i] \in {"live", "deleting"}}) <= 1
RefusedUnchanged == outcome = "refused" => db = before
OperationWithState == \A i \in IDs :
  /\ (db.row[i] = "absent") <=> (db.kind[i] = None)
  /\ (db.kind[i] \in {"stored", "waits", "import"}) <=> (db.create[i] # "none")
  /\ (db.row[i] = "deleting") <=> (db.remove[i] = "waiting")
  /\ (db.row[i] = "gone") <=> (db.remove[i] = "done")
AcceptedWorkKept == \A i \in IDs : (db.kind[i] = "job") <=> (db.work[i] # "none")
WaitingEndsWithTarget == \A i \in IDs :
  /\ db.row[i] = "gone" => /\ db.create[i] # "waiting"
                           /\ db.work[i] \notin {"pending", "running"}
  /\ db.row[i] = "deleting" => db.work[i] = "running"
NoFalseSuccess == \A i \in IDs :
  db.kind[i] = "waits" => db.create[i] = IF db.row[i] = "live" THEN "waiting" ELSE "withdrawn"
FailedImportStoresNothing == \A i \in IDs : (db.create[i] = "failed") <=> (db.row[i] = "failed")
ResultWithFinalState == \A i \in IDs : (db.result[i] > 0) <=> (db.work[i] = "done")
ResultOnce == \A i \in IDs : db.result[i] <= 1
Spec == Init /\ [][Next]_vars
=============================================================================
