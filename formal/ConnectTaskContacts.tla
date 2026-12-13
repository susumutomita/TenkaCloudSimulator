-------------------------- MODULE ConnectTaskContacts --------------------------
\* Amazon Connect task contacts in one instance: a flow is published only
\* when its content validates, a task starts only on the published flow after
\* both authorization checks, the flow queues the task while the queue has
\* room and otherwise ends it, StopContact ends only an active task, and an
\* active task expires when its maximum duration ends, evaluated on read.
EXTENDS Naturals, FiniteSets
CONSTANTS Contacts, Capacity, Duration, Horizon
VARIABLES now, published, validated, status, started, ended, reason,
          op, allowed, priorStatus, priorReason
vars == <<now, published, validated, status, started, ended, reason, op, allowed, priorStatus, priorReason>>

Times == 0..Horizon
Reasons == {"none", "flow", "api"}

\* The documented task duration, applied when a contact is read.
Expired(c) == status[c] = "queued" /\ now >= started[c] + Duration
Effective(c) == IF Expired(c) THEN "ended" ELSE status[c]
Queued == {c \in Contacts : Effective(c) = "queued"}

Init == /\ now = 0 /\ published = FALSE /\ validated = FALSE
        /\ status = [c \in Contacts |-> "none"] /\ started = [c \in Contacts |-> 0]
        /\ ended = [c \in Contacts |-> 0] /\ reason = [c \in Contacts |-> "none"]
        /\ op = "none" /\ allowed = TRUE
        /\ priorStatus = status /\ priorReason = reason

Remember == priorStatus' = status /\ priorReason' = reason

\* validated records that content passing validation was submitted.
Publish(valid) == /\ published' = (published \/ valid) /\ validated' = (validated \/ valid)
                  /\ op' = "publish" /\ allowed' = TRUE /\ Remember
                  /\ UNCHANGED <<now, status, started, ended, reason>>

Start(c, flowAllowed, contactAllowed, gold) ==
  LET ok == flowAllowed /\ contactAllowed /\ published
      room == Cardinality(Queued) < Capacity
  IN /\ status[c] = "none"
     /\ op' = "start" /\ allowed' = (flowAllowed /\ contactAllowed) /\ Remember
     /\ IF ok
          THEN /\ started' = [started EXCEPT ![c] = now]
               /\ IF gold /\ room
                    THEN /\ status' = [status EXCEPT ![c] = "queued"]
                         /\ UNCHANGED <<ended, reason>>
                    ELSE /\ status' = [status EXCEPT ![c] = "ended"]
                         /\ ended' = [ended EXCEPT ![c] = now]
                         /\ reason' = [reason EXCEPT ![c] = "flow"]
          ELSE UNCHANGED <<status, started, ended, reason>>
     /\ UNCHANGED <<now, published, validated>>

Stop(c, permit) ==
  LET ok == permit /\ Effective(c) = "queued"
  IN /\ status[c] # "none"
     /\ op' = "stop" /\ allowed' = permit /\ Remember
     /\ IF ok
          THEN /\ status' = [status EXCEPT ![c] = "ended"]
               /\ ended' = [ended EXCEPT ![c] = now]
               /\ reason' = [reason EXCEPT ![c] = "api"]
          ELSE UNCHANGED <<status, ended, reason>>
     /\ UNCHANGED <<now, published, validated, started>>

Tick == /\ now < Horizon /\ now' = now + 1
        /\ op' = "tick" /\ allowed' = TRUE /\ Remember
        /\ UNCHANGED <<published, validated, status, started, ended, reason>>

Next == \/ \E v \in BOOLEAN : Publish(v)
        \/ \E c \in Contacts, f, k, g \in BOOLEAN : Start(c, f, k, g)
        \/ \E c \in Contacts, p \in BOOLEAN : Stop(c, p)
        \/ Tick

Spec == Init /\ [][Next]_vars

TypeOK == /\ now \in Times /\ published \in BOOLEAN /\ validated \in BOOLEAN
          /\ status \in [Contacts -> {"none", "queued", "ended"}]
          /\ started \in [Contacts -> Times] /\ ended \in [Contacts -> Times]
          /\ reason \in [Contacts -> Reasons] /\ allowed \in BOOLEAN

\* Only content that validates is published.
ValidContentOnly == published => validated
\* A task exists only after its flow was published.
PublishedFlowOnly == (\E c \in Contacts : status[c] # "none") => published
\* MaxContacts of the queue bounds the active queued tasks.
QueueCapacity == Cardinality(Queued) <= Capacity
\* A denied request changes no contact.
FailedWriteFrame == ~allowed => (status = priorStatus /\ reason = priorReason)
\* An active task is younger than its maximum duration.
ExpiryBound == \A c \in Contacts : Effective(c) = "queued" => now < started[c] + Duration
\* StopContact ended the task while it was still active.
StopOnlyActive == \A c \in Contacts : reason[c] = "api" => ended[c] < started[c] + Duration
\* A flow that does not queue the task ends it at its start.
FlowEndsAtStart == \A c \in Contacts : reason[c] = "flow" => ended[c] = started[c]
=============================================================================
