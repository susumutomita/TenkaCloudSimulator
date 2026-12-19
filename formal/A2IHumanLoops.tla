---------------------------- MODULE A2IHumanLoops ----------------------------
\* Bounded model of the Amazon Augmented AI human loop lifecycle in
\* internal/aws/catalog/a2i_human_loops.go: two loop names in one Region, each
\* started at most MaxGen times, a second Region holding one fixed loop that is
\* only read, one
\* custom-task flow definition per Region that the team can delete or that the
\* output bridge can refuse, two inputs, a per-flow in-flight quota, the
\* operator's synthetic completion with a fixed task count, and independent
\* authorization decisions per call.
EXTENDS Naturals, FiniteSets
CONSTANTS Quota, TaskCount, MaxGen
VARIABLES loops, gen, outputs, flows, last, changed, permit, prior, answered, shown
vars == <<loops, gen, outputs, flows, last, changed, permit, prior, answered, shown>>
Regions == {"east", "west"}
Names == {"a", "b"}
\* A started loop is identified by its key and generation, as the output key
\* includes the creation time.
Keys == {<<"east", "a">>, <<"east", "b">>, <<"west", "a">>}
Writable == {<<"east", "a">>, <<"east", "b">>}
Inputs == {"i1", "i2"}
Answers == {TaskCount - 1, TaskCount}
StatusSet == {"InProgress", "Completed", "Stopped"}
NoLoop == [status |-> "None"]
Refusals == {"refused", "noflow", "conflict", "quota", "stopRefused", "deleteRefused", "completeRefused"}
Results == Refusals \cup {"none", "stored", "replay", "stopped", "stopNoop", "deleted", "completed", "read", "flowDeleted"}

Loop(r, n) == loops[<<r, n>>]
Exists(r, n) == <<r, n>> \in Keys /\ Loop(r, n) # NoLoop
InFlight(r) == Cardinality({n \in Names : Exists(r, n) /\ Loop(r, n).status = "InProgress"})

Init == /\ loops = [k \in Keys |-> IF k \in Writable THEN NoLoop ELSE [status |-> "InProgress", input |-> "i1", id |-> 1]]
        /\ gen = [k \in Keys |-> IF k \in Writable THEN 0 ELSE 1] /\ outputs = {}
        /\ flows = [r \in Regions |-> TRUE]
        /\ last = "none" /\ changed = FALSE /\ permit = TRUE /\ prior = "None"
        /\ answered = 0 /\ shown = "none"

Frame(result, allow) ==
  /\ last' = result /\ permit' = allow
  /\ changed' = (loops' # loops \/ outputs' # outputs)
  /\ shown' = "none"

\* StartHumanLoop: authorized on the flow ARN, then the flow, the name and the
\* quota are checked in one transaction.
Start(r, n, i, allow) ==
  /\ gen[<<r, n>>] < MaxGen
  /\ prior' = IF flows[r] THEN "Flow" ELSE "NoFlow"
  /\ answered' = 0 /\ UNCHANGED <<outputs, flows>>
  /\ IF ~allow THEN /\ UNCHANGED <<loops, gen>> /\ Frame("refused", allow)
     ELSE IF ~flows[r] THEN /\ UNCHANGED <<loops, gen>> /\ Frame("noflow", allow)
     ELSE IF Exists(r, n) THEN
          IF Loop(r, n).status = "InProgress" /\ Loop(r, n).input = i
          THEN /\ UNCHANGED <<loops, gen>> /\ Frame("replay", allow)
          ELSE /\ UNCHANGED <<loops, gen>> /\ Frame("conflict", allow)
     ELSE IF InFlight(r) >= Quota THEN /\ UNCHANGED <<loops, gen>> /\ Frame("quota", allow)
     ELSE /\ gen' = [gen EXCEPT ![<<r, n>>] = @ + 1]
          /\ loops' = [loops EXCEPT ![<<r, n>>] = [status |-> "InProgress", input |-> i, id |-> gen'[<<r, n>>]]]
          /\ Frame("stored", allow)

\* StopHumanLoop: a stopped loop stays stopped, a completed loop is refused.
Stop(r, n, allow) ==
  /\ prior' = IF Exists(r, n) THEN Loop(r, n).status ELSE "None"
  /\ answered' = 0 /\ UNCHANGED <<outputs, flows, gen>>
  /\ IF ~allow \/ ~Exists(r, n) THEN /\ UNCHANGED loops /\ Frame("refused", allow)
     ELSE IF Loop(r, n).status = "Stopped" THEN /\ UNCHANGED loops /\ Frame("stopNoop", allow)
     ELSE IF Loop(r, n).status = "Completed" THEN /\ UNCHANGED loops /\ Frame("stopRefused", allow)
     ELSE /\ loops' = [loops EXCEPT ![<<r, n>>].status = "Stopped"] /\ Frame("stopped", allow)

\* DeleteHumanLoop: only a loop that is no longer in progress is removed. Its
\* output object stays in S3.
Delete(r, n, allow) ==
  /\ prior' = IF Exists(r, n) THEN Loop(r, n).status ELSE "None"
  /\ answered' = 0 /\ UNCHANGED <<outputs, flows, gen>>
  /\ IF ~allow \/ ~Exists(r, n) THEN /\ UNCHANGED loops /\ Frame("refused", allow)
     ELSE IF Loop(r, n).status = "InProgress" THEN /\ UNCHANGED loops /\ Frame("deleteRefused", allow)
     ELSE /\ loops' = [loops EXCEPT ![<<r, n>>] = NoLoop] /\ Frame("deleted", allow)

\* The operator's synthetic reviewer: the loop must be in progress, its flow
\* must still exist, the answers must match the task count and the output
\* bridge (execution role, policy, bucket) must accept the write. The output
\* write and the status change commit together or not at all.
Complete(r, n, k, bridge) ==
  /\ prior' = IF Exists(r, n) THEN Loop(r, n).status ELSE "None"
  /\ UNCHANGED <<flows, gen>>
  /\ IF Exists(r, n) /\ Loop(r, n).status = "InProgress" /\ flows[r] /\ k = TaskCount /\ bridge
     THEN /\ outputs' = outputs \cup {<<r, n, Loop(r, n).id>>}
          /\ loops' = [loops EXCEPT ![<<r, n>>].status = "Completed"]
          /\ answered' = k /\ Frame("completed", bridge)
     ELSE /\ UNCHANGED <<loops, outputs>> /\ answered' = 0 /\ Frame("completeRefused", bridge)

\* DescribeHumanLoop: a loop is found only in its own Region.
Describe(r, n, allow) ==
  /\ UNCHANGED <<loops, gen, outputs, flows, answered>>
  /\ last' = "read" /\ permit' = allow /\ changed' = FALSE /\ prior' = r
  /\ shown' = IF allow /\ Exists(r, n) THEN r ELSE "none"

\* The team deletes the flow definition through SageMaker; its loops remain.
DeleteFlow(r) ==
  /\ flows[r] /\ flows' = [flows EXCEPT ![r] = FALSE]
  /\ UNCHANGED <<loops, gen, outputs, answered>>
  /\ last' = "flowDeleted" /\ permit' = TRUE /\ changed' = FALSE /\ prior' = "None" /\ shown' = "none"

\* Writes range over the modeled keys; a describe may name any Region and name.
Next == \/ \E key \in Writable, i \in Inputs, a \in BOOLEAN : Start(key[1], key[2], i, a)
        \/ \E key \in Writable, a \in BOOLEAN : Stop(key[1], key[2], a) \/ Delete(key[1], key[2], a)
        \/ \E r \in Regions, n \in Names, a \in BOOLEAN : Describe(r, n, a)
        \/ \E key \in Writable, k \in Answers, b \in BOOLEAN : Complete(key[1], key[2], k, b)
        \/ DeleteFlow("east")

Spec == Init /\ [][Next]_vars

TypeOK == /\ \A key \in Keys : loops[key] = NoLoop \/ loops[key].status \in StatusSet
          /\ \A key \in Keys : gen[key] \in 0..MaxGen
          /\ last \in Results /\ outputs \subseteq Regions \X Names \X (1..MaxGen)
RefusedFrame == last \in Refusals => ~changed
AuthorizedChange == changed => permit
IdempotentStart == last = "replay" => ~changed
StartNeedsFlow == last = "stored" => prior = "Flow"
CompletedHasOutput == \A key \in Keys :
  (loops[key] # NoLoop /\ loops[key].status = "Completed") => <<key[1], key[2], loops[key].id>> \in outputs
OutputOnlyWhenCompleted == \A key \in Keys :
  (loops[key] # NoLoop /\ loops[key].status # "Completed") => <<key[1], key[2], loops[key].id>> \notin outputs
CompleteFromInProgress == last = "completed" => prior = "InProgress" /\ answered = TaskCount
DeleteNotInProgress == last = "deleted" => prior \in {"Completed", "Stopped"}
StopOnlyInProgress == last = "stopped" => prior = "InProgress"
QuotaRespected == \A r \in Regions : InFlight(r) <= Quota
\* A describe answers only from the Region it was sent to (prior holds it).
RegionIsolation == shown # "none" => shown = prior
=============================================================================
