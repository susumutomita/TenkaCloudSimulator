--------------------- MODULE GCPErrorReporting ---------------------
EXTENDS Naturals
VARIABLES status, logs, events, witness
vars == <<status, logs, events, witness>>
States == {"MISSING","OPEN","ACKNOWLEDGED","RESOLVED","MUTED"}
Record(s,l,e) == [status |-> s, logs |-> l, events |-> e]
Init == /\ status = "MISSING" /\ logs = 0 /\ events = 0
        /\ witness = [kind |-> "Init", prior |-> Record("MISSING",0,0), authorized |-> TRUE]
Track(k, a) == witness' = [kind |-> k, prior |-> Record(status,logs,events), authorized |-> a]
Report(owner, project, fault) ==
    LET admitted == owner /\ project /\ ~fault /\ logs < 2
    IN /\ Track(IF admitted THEN "Report" ELSE "Refusal", owner /\ project)
       /\ IF admitted THEN
              /\ logs' = logs + 1
              /\ events' = IF status = "MUTED" THEN events ELSE events + 1
              /\ status' = IF status \in {"MISSING","RESOLVED"} THEN "OPEN" ELSE status
          ELSE UNCHANGED <<logs, events, status>>
Update(s) == /\ status # "MISSING" /\ s \in (States \ {"MISSING"})
             /\ status' = s /\ UNCHANGED <<logs, events>> /\ Track("Update", TRUE)
Clear == /\ events' = 0 /\ logs' = logs
         /\ status' = IF status = "RESOLVED" THEN "OPEN" ELSE status
         /\ Track("Clear", TRUE)
Restart == /\ UNCHANGED <<status, logs, events>> /\ Track("Restart", TRUE)
Next == Clear \/ Restart \/ (\E s \in States : Update(s))
        \/ (\E o,p,f \in BOOLEAN : Report(o,p,f))
TypeOK == /\ status \in States /\ logs \in Nat /\ events \in Nat
ProjectAuthority == witness.kind = "Report" => witness.authorized
SourceReceipt == witness.kind = "Report" => logs = witness.prior.logs + 1
OccurrenceReceipt == witness.kind = "Report" =>
    events = IF witness.prior.status = "MUTED" THEN witness.prior.events ELSE witness.prior.events + 1
RecurrenceState == witness.kind = "Report" => status =
    IF witness.prior.status \in {"MISSING","RESOLVED"} THEN "OPEN" ELSE witness.prior.status
CleanupPreservesOriginal == witness.kind = "Clear" => events = 0 /\ logs = witness.prior.logs /\
    status = IF witness.prior.status = "RESOLVED" THEN "OPEN" ELSE witness.prior.status
RefusalFrame == witness.kind = "Refusal" => Record(status,logs,events) = witness.prior
RestartFrame == witness.kind = "Restart" => Record(status,logs,events) = witness.prior
BoundedStorage == logs <= 2 /\ events <= logs
Spec == Init /\ [][Next]_vars
====================================================================
