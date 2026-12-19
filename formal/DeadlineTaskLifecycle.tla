------------------------- MODULE DeadlineTaskLifecycle -------------------------
\* Bounded model of the AWS Deadline Cloud job, step and task lifecycle in
\* internal/aws/catalog/deadline_jobs.go: one job with a step A of two tasks
\* and a step B of one task that depends on A, the UpdateJob, UpdateStep and
\* UpdateTask target statuses of the Developer Guide page "Modify a job in
\* Deadline Cloud", the dependency rules of "Schedule jobs in Deadline Cloud",
\* the archive and an authorization decision per call. No worker runs a task.
EXTENDS Naturals, FiniteSets
VARIABLES tasks, lifecycle, prev, last, target, changed, permit, frozen
vars == <<tasks, lifecycle, prev, last, target, changed, permit, frozen>>

A == {"a1", "a2"}
B == {"b1"}
Tasks == A \cup B
Steps == {"A", "B"}
Status == {"PENDING", "READY", "SUSPENDED", "CANCELED", "FAILED", "SUCCEEDED"}
Targets == {"READY", "PENDING", "CANCELED", "FAILED", "SUCCEEDED", "SUSPENDED"}
Results == {"none", "denied", "conflict", "job", "step", "task", "archived"}
Members(s) == IF s = "A" THEN A ELSE B

\* The simulator's summary of a set of tasks.
Agg(t, S) ==
  IF \A x \in S : t[x] = "SUCCEEDED" THEN "SUCCEEDED"
  ELSE IF \E x \in S : t[x] = "READY" THEN "READY"
  ELSE IF \E x \in S : t[x] = "PENDING" THEN "PENDING"
  ELSE IF \E x \in S : t[x] = "SUSPENDED" THEN "SUSPENDED"
  ELSE IF \E x \in S : t[x] = "FAILED" THEN "FAILED"
  ELSE "CANCELED"

\* The effect of a job or step target on one task.
Effect(status, goal) ==
  CASE goal \in {"READY", "PENDING"} -> "READY"
    [] goal = "CANCELED" -> IF status \in {"SUCCEEDED", "FAILED"} THEN status ELSE "CANCELED"
    [] goal = "FAILED" -> IF status = "SUCCEEDED" THEN status ELSE "FAILED"
    [] goal = "SUCCEEDED" -> "SUCCEEDED"
    [] OTHER -> IF status \in {"SUCCEEDED", "CANCELED", "FAILED"} THEN status ELSE "SUSPENDED"

\* A requeue leaves B PENDING while A has not succeeded.
Hold(t, requeued) ==
  [x \in Tasks |-> IF x \in B /\ x \in requeued /\ t[x] = "READY" /\ Agg(t, A) # "SUCCEEDED" THEN "PENDING" ELSE t[x]]

\* After a change: B is released when A has succeeded and canceled when A
\* newly failed or was canceled.
Propagate(before, t) ==
  LET dead == Agg(t, A) \in {"FAILED", "CANCELED"} /\ Agg(before, A) # Agg(t, A)
  IN [x \in Tasks |-> IF x \in B /\ dead /\ t[x] \in {"PENDING", "READY", "SUSPENDED"} THEN "CANCELED"
                      ELSE IF x \in B /\ ~dead /\ Agg(t, A) = "SUCCEEDED" /\ t[x] = "PENDING" THEN "READY"
                      ELSE t[x]]

Init == /\ tasks = [x \in Tasks |-> IF x \in B THEN "PENDING" ELSE "READY"]
        /\ lifecycle = "CREATE_COMPLETE" /\ prev = tasks /\ last = "none" /\ target = "none"
        /\ changed = FALSE /\ permit = TRUE /\ frozen = tasks

Refuse(result, allow) ==
  /\ UNCHANGED <<tasks, lifecycle, frozen>> /\ prev' = tasks /\ target' = "none"
  /\ last' = result /\ changed' = FALSE /\ permit' = allow

Apply(S, goal, result, allow) ==
  IF ~allow THEN Refuse("denied", allow)
  ELSE IF lifecycle = "ARCHIVED" THEN Refuse("conflict", allow)
  ELSE LET set == [x \in Tasks |-> IF x \in S THEN Effect(tasks[x], goal) ELSE tasks[x]]
           held == IF goal \in {"READY", "PENDING"} THEN Hold(set, S) ELSE set
       IN /\ tasks' = Propagate(tasks, held) /\ prev' = tasks /\ target' = goal
          /\ UNCHANGED <<lifecycle, frozen>>
          /\ last' = result /\ changed' = (tasks' # tasks) /\ permit' = allow

UpdateJob(goal, allow) == Apply(Tasks, goal, "job", allow)
UpdateStep(s, goal, allow) == Apply(Members(s), goal, "step", allow)

\* UpdateTask sets exactly the requested status.
UpdateTask(x, goal, allow) ==
  IF ~allow THEN Refuse("denied", allow)
  ELSE IF lifecycle = "ARCHIVED" THEN Refuse("conflict", allow)
  ELSE /\ tasks' = Propagate(tasks, [tasks EXCEPT ![x] = goal]) /\ prev' = tasks /\ target' = goal
       /\ UNCHANGED <<lifecycle, frozen>>
       /\ last' = "task" /\ changed' = (tasks' # tasks) /\ permit' = allow

Archive(allow) ==
  IF ~allow THEN Refuse("denied", allow)
  ELSE IF lifecycle = "ARCHIVED" \/ Agg(tasks, Tasks) \notin {"FAILED", "CANCELED", "SUCCEEDED", "SUSPENDED"} THEN Refuse("conflict", allow)
  ELSE /\ lifecycle' = "ARCHIVED" /\ frozen' = tasks /\ UNCHANGED tasks /\ prev' = tasks /\ target' = "none"
       /\ last' = "archived" /\ changed' = TRUE /\ permit' = allow

Next == \/ \E t \in Targets, a \in BOOLEAN : UpdateJob(t, a)
        \/ \E s \in Steps, t \in Targets, a \in BOOLEAN : UpdateStep(s, t, a)
        \/ \E x \in Tasks, t \in Targets, a \in BOOLEAN : UpdateTask(x, t, a)
        \/ \E a \in BOOLEAN : Archive(a)

Spec == Init /\ [][Next]_vars

TypeOK == /\ tasks \in [Tasks -> Status] /\ prev \in [Tasks -> Status]
          /\ lifecycle \in {"CREATE_COMPLETE", "ARCHIVED"} /\ last \in Results
RefusedFrame == last \in {"denied", "conflict"} => ~changed /\ tasks = prev
AuthorizedChange == changed => permit
ArchivedFrozen == lifecycle = "ARCHIVED" => tasks = frozen
ArchiveSettled == lifecycle = "ARCHIVED" => Agg(frozen, Tasks) \in {"FAILED", "CANCELED", "SUCCEEDED", "SUSPENDED"}
\* A job or step cancel, fail or suspend keeps the tasks the page names.
Bulk == last \in {"job", "step"}
CancelKeepsFinished == Bulk /\ target = "CANCELED" => \A x \in Tasks : prev[x] \in {"SUCCEEDED", "FAILED"} => tasks[x] = prev[x]
FailKeepsSucceeded == Bulk /\ target = "FAILED" => \A x \in Tasks : prev[x] = "SUCCEEDED" => tasks[x] = "SUCCEEDED"
SuspendKeepsFinished == Bulk /\ target = "SUSPENDED" => \A x \in Tasks : prev[x] \in {"SUCCEEDED", "CANCELED", "FAILED"} => tasks[x] = prev[x]
\* A job requeue holds B PENDING because A has not succeeded again.
RequeueHoldsDependents == last = "job" /\ target \in {"READY", "PENDING"} => tasks["b1"] = "PENDING"
ReleasedWhenSatisfied == Agg(tasks, A) = "SUCCEEDED" => tasks["b1"] # "PENDING"
CanceledWhenDependencyFails ==
  Agg(tasks, A) \in {"FAILED", "CANCELED"} /\ Agg(prev, A) # Agg(tasks, A) => tasks["b1"] \notin {"PENDING", "READY", "SUSPENDED"}
=============================================================================
