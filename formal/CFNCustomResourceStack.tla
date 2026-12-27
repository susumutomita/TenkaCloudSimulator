----------------------- MODULE CFNCustomResourceStack -----------------------
EXTENDS Naturals
Resources == 1..2
VARIABLES status, res, flight, native, runs, effect, asked, proof
\* One versioned bucket and one key per logical owner. written remembers who
\* wrote versions or markers. disposed records which histories were removed by
\* the native transaction. A separate writer can add unrelated history.
VARIABLES written, confirmed, disposed, foreign
history == <<written, confirmed, disposed, foreign>>
vars == <<status, res, flight, native, runs, effect, asked, proof, history>>

\* flight is the saved request. owner is FALSE once the process that saved it
\* is gone. effect is an outstanding obligation to send Delete unless retained.
\* asked says that the function got the Create request, or may have got it before
\* a stop, which leaves no trace of the start.
NoFlight == [r |-> 0, kind |-> "NONE", answer |-> "NONE", ran |-> FALSE, marked |-> FALSE, owner |-> FALSE]
Request(r, kind) == [r |-> r, kind |-> kind, answer |-> "PENDING", ran |-> FALSE, marked |-> FALSE, owner |-> TRUE]
Removing == {"ROLLBACK_IN_PROGRESS", "DELETE_IN_PROGRESS"}
Idle == flight.kind = "NONE"

Init == /\ status = "CREATE_IN_PROGRESS" /\ native = TRUE /\ flight = NoFlight
        /\ res = [r \in Resources |-> "WAITING"]
        /\ runs = [r \in Resources |-> 0] /\ effect = [r \in Resources |-> FALSE]
        /\ asked = [r \in Resources |-> FALSE] /\ proof = TRUE
        /\ written = {} /\ confirmed = {} /\ disposed = {} /\ foreign = FALSE

SendCreate(r) ==
    /\ status = "CREATE_IN_PROGRESS" /\ Idle /\ res[r] = "WAITING"
    /\ \A q \in Resources : q < r => res[q] = "COMPLETE"
    /\ flight' = Request(r, "Create")
    /\ UNCHANGED <<status, res, native, runs, effect, asked, proof, history>>

\* No request is saved: the function, its role or a property is not usable.
RefuseCreate(r) ==
    /\ status = "CREATE_IN_PROGRESS" /\ Idle /\ res[r] = "WAITING"
    /\ \A q \in Resources : q < r => res[q] = "COMPLETE"
    /\ res' = [res EXCEPT ![r] = "GONE"] /\ status' = "ROLLBACK_IN_PROGRESS"
    /\ UNCHANGED <<flight, native, runs, effect, asked, proof, history>>

SendDelete(r, retain) ==
    /\ status \in Removing /\ Idle /\ res[r] \in {"COMPLETE", "FAILED"}
    /\ \A q \in Resources : q > r => res[q] \in {"WAITING", "GONE"}
    /\ (retain => r \in written)
    /\ res' = IF retain THEN [res EXCEPT ![r] = "GONE"] ELSE res
    /\ effect' = IF retain THEN [effect EXCEPT ![r] = FALSE] ELSE effect
    /\ flight' = IF retain THEN NoFlight ELSE Request(r, "Delete")
    /\ UNCHANGED <<status, native, runs, asked, proof, history>>

\* The function runs after its request is saved, and only for its own process.
\* On Create a write saves a version. On Delete it adds a delete marker.
\* A retry after a stop cannot acknowledge a previous request's marker.
Run(write) ==
       /\ ~Idle /\ flight.owner /\ ~flight.ran /\ flight.answer = "PENDING"
       /\ flight' = [flight EXCEPT !.ran = TRUE, !.marked = (write /\ flight.kind = "Delete")]
       /\ written' = IF write THEN written \cup {flight.r} ELSE written
       /\ UNCHANGED <<confirmed, disposed, foreign>>
       /\ runs' = IF flight.kind = "Create" THEN [runs EXCEPT ![flight.r] = @ + 1] ELSE runs
       /\ effect' = IF flight.kind = "Create" THEN [effect EXCEPT ![flight.r] = TRUE] ELSE effect
       /\ asked' = [asked EXCEPT ![flight.r] = TRUE]
       /\ UNCHANGED <<status, res, native, proof>>

Answer(result) ==
    /\ flight.ran /\ flight.answer = "PENDING"
    /\ flight' = [flight EXCEPT !.answer = result]
    /\ confirmed' = IF flight.marked /\ result = "SUCCESS" THEN confirmed \cup {flight.r} ELSE confirmed
    /\ UNCHANGED <<written, disposed, foreign>>
    /\ effect' = IF flight.kind = "Delete" /\ result = "SUCCESS" THEN [effect EXCEPT ![flight.r] = FALSE] ELSE effect
    /\ UNCHANGED <<status, res, native, runs, asked, proof>>

Stop == /\ flight.owner /\ flight' = [flight EXCEPT !.owner = FALSE]
        /\ asked' = [asked EXCEPT ![flight.r] = TRUE]
        /\ UNCHANGED <<status, res, native, runs, effect, proof, history>>

\* A request ends with its function, with a stop, or when its function cannot
\* start, so it can end in every state.
SettleCreate ==
    /\ ~Idle /\ flight.kind = "Create"
    /\ LET next == IF flight.answer = "SUCCESS" THEN "COMPLETE"
                   ELSE IF asked[flight.r] THEN "FAILED" ELSE "GONE"
       IN /\ res' = [res EXCEPT ![flight.r] = next]
          /\ status' = IF next \in {"FAILED", "GONE"} /\ status = "CREATE_IN_PROGRESS" THEN "ROLLBACK_IN_PROGRESS" ELSE status
          /\ proof' = (proof /\ (flight.answer = "SUCCESS" => next = "COMPLETE"))
    /\ flight' = NoFlight /\ UNCHANGED <<native, runs, effect, asked, history>>

SettleDelete ==
    /\ ~Idle /\ flight.kind = "Delete"
    /\ LET done == flight.answer = "SUCCESS"
           again == ~flight.owner /\ flight.answer = "PENDING"
       IN /\ res' = IF done THEN [res EXCEPT ![flight.r] = "GONE"] ELSE res
          /\ status' = IF done \/ again THEN status
                       ELSE IF status = "DELETE_IN_PROGRESS" THEN "DELETE_FAILED" ELSE "ROLLBACK_FAILED"
    /\ flight' = NoFlight /\ UNCHANGED <<native, runs, effect, asked, proof, history>>

FinishCreate ==
    /\ status = "CREATE_IN_PROGRESS" /\ Idle
    /\ \A r \in Resources : res[r] = "COMPLETE"
    /\ status' = "CREATE_COMPLETE" /\ UNCHANGED <<res, flight, native, runs, effect, asked, proof, history>>

\* An operator can repair an unrelated version or marker after a refusal.
OutsideChange ==
    /\ native /\ (~foreign \/ status \in {"ROLLBACK_FAILED", "DELETE_FAILED"})
    /\ foreign' = ~foreign
    /\ UNCHANGED <<status, res, flight, native, runs, effect, asked, proof, written, confirmed, disposed>>

RemoveNative(allowed) ==
    /\ status \in Removing /\ Idle
    /\ \A r \in Resources : res[r] \in {"WAITING", "GONE"}
    /\ LET commit == allowed /\ ~foreign /\ written \subseteq confirmed
       IN /\ native' = (native /\ ~commit)
          /\ disposed' = IF commit THEN written ELSE disposed
          /\ status' = IF status = "DELETE_IN_PROGRESS"
                       THEN (IF commit THEN "DELETED" ELSE "DELETE_FAILED")
                       ELSE (IF commit THEN "ROLLBACK_COMPLETE" ELSE "ROLLBACK_FAILED")
    /\ UNCHANGED <<res, flight, runs, effect, asked, proof, written, confirmed, foreign>>

DeleteStack ==
    /\ status \notin {"DELETE_IN_PROGRESS", "DELETED"} /\ status' = "DELETE_IN_PROGRESS"
    /\ flight' = IF flight.kind = "Create" /\ flight.answer = "PENDING"
                 THEN [flight EXCEPT !.answer = "CANCELLED"] ELSE flight
    /\ UNCHANGED <<res, native, runs, effect, asked, proof, history>>

Next == Stop \/ SettleCreate \/ SettleDelete \/ FinishCreate \/ DeleteStack \/ OutsideChange
        \/ (\E write \in BOOLEAN : Run(write))
        \/ (\E r \in Resources : SendCreate(r) \/ RefuseCreate(r) \/ (\E keep \in BOOLEAN : SendDelete(r, keep)))
        \/ (\E result \in {"SUCCESS", "FAILED"} : Answer(result))
        \/ (\E allowed \in BOOLEAN : RemoveNative(allowed))

TypeOK == /\ status \in Removing \cup {"CREATE_IN_PROGRESS", "CREATE_COMPLETE", "ROLLBACK_COMPLETE", "ROLLBACK_FAILED", "DELETE_FAILED", "DELETED"}
          /\ res \in [Resources -> {"WAITING", "COMPLETE", "FAILED", "GONE"}]
          /\ native \in BOOLEAN /\ effect \in [Resources -> BOOLEAN] /\ runs \in [Resources -> Nat]
          /\ asked \in [Resources -> BOOLEAN]
          /\ flight.answer \in {"NONE", "PENDING", "SUCCESS", "FAILED", "CANCELLED"}
          /\ written \subseteq Resources /\ confirmed \subseteq written /\ disposed \subseteq written
          /\ foreign \in BOOLEAN /\ flight.marked \in BOOLEAN
CreateRunsOnce == \A r \in Resources : runs[r] <= 1
\* A creation that goes on has nothing that failed: else nobody would end it.
FailureEndsCreation == status = "CREATE_IN_PROGRESS" => \A r \in Resources : res[r] \in {"WAITING", "COMPLETE"}
CompleteIsWhole == status = "CREATE_COMPLETE" => native /\ \A r \in Resources : res[r] = "COMPLETE"
NativeOutlivesEffects == ~native => \A r \in Resources : ~effect[r]
ReverseRemoval == flight.kind = "Delete" => \A q \in Resources : q > flight.r => ~effect[q]
DeleteFollowsCreate == flight.kind = "Delete" => asked[flight.r]
AcceptedAnswerIsUsed == proof
OnlyConfirmedHistory == disposed \subseteq confirmed
RemovalIsAtomic == native => disposed = {}
NoHistoryLeft == status \in {"DELETED", "ROLLBACK_COMPLETE"} => ~native /\ ~foreign /\ disposed = written
Spec == Init /\ [][Next]_vars
=============================================================================
