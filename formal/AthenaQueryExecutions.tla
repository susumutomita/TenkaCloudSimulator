----------------------- MODULE AthenaQueryExecutions -----------------------
EXTENDS Naturals, FiniteSets
(* Two Regions with one workgroup name each, two execution slots and a clock.
   An execution's state is a function of its stored submission tick, its
   stored cancellation tick and the clock; no action finishes an execution. *)
Regions == {"r1","r2"}
Ids == {1,2}
MaxClock == 3
Quota == 1
VARIABLES clock, group, exec, seen, term, removed
vars == <<clock,group,exec,seen,term,removed>>
Absent == [present |-> FALSE, region |-> "r1", at |-> 0, cancelled |-> FALSE, ok |-> TRUE, result |-> FALSE, admitted |-> TRUE]
Init == /\ clock=0 /\ group=[r \in Regions |-> "none"] /\ exec=[i \in Ids |-> Absent]
        /\ seen=[i \in Ids |-> "nothing"] /\ term=[i \in Ids |-> "none"]
        /\ removed=[i \in Ids |-> [by |-> "none", of |-> "none", plain |-> FALSE]]

State(i) == IF exec[i].cancelled THEN "CANCELLED"
            ELSE IF clock < exec[i].at+1 THEN "QUEUED"
            ELSE IF clock < exec[i].at+2 THEN "RUNNING"
            ELSE IF exec[i].ok THEN "SUCCEEDED" ELSE "FAILED"
Active(i) == exec[i].present /\ State(i) \in {"QUEUED","RUNNING"}
ActiveIn(r) == Cardinality({i \in Ids : Active(i) /\ exec[i].region=r})

Tick == /\ clock < MaxClock /\ clock'=clock+1 /\ UNCHANGED <<group,exec,seen,term,removed>>
Create(r,managed) == /\ group[r]="none" /\ group'=[group EXCEPT ![r]=IF managed THEN "managed" ELSE "plain"]
                     /\ UNCHANGED <<clock,exec,seen,term,removed>>
(* allowed: the IAM decision on the workgroup for StartQueryExecution; valid: the statement is in the
   supported subset; found: its table exists; durable: the commit succeeds. *)
Start(i,r,allowed,valid,found,durable) ==
  LET admit == allowed /\ valid /\ durable /\ group[r]="managed" /\ ActiveIn(r) < Quota
  IN /\ ~exec[i].present
     /\ exec'=IF admit THEN [exec EXCEPT ![i]=[present |-> TRUE, region |-> r, at |-> clock, cancelled |-> FALSE, ok |-> found, result |-> found,
                                               admitted |-> allowed /\ valid /\ durable /\ group[r]="managed"]]
              ELSE exec
     /\ seen'=[seen EXCEPT ![i]="nothing"] /\ term'=[term EXCEPT ![i]="none"]
     /\ removed'=[removed EXCEPT ![i]=[by |-> "none", of |-> "none", plain |-> FALSE]]
     /\ UNCHANGED <<clock,group>>
Stop(i) ==
  /\ exec[i].present
  /\ exec'=IF Active(i) THEN [exec EXCEPT ![i].cancelled=TRUE, ![i].result=FALSE] ELSE exec
  /\ UNCHANGED <<clock,group,seen,term,removed>>
Results(i) ==
  /\ exec[i].present
  /\ seen'=[seen EXCEPT ![i]=IF State(i)="SUCCEEDED" /\ exec[i].result THEN "rows" ELSE "refused"]
  /\ UNCHANGED <<clock,group,exec,term,removed>>
Observe(i) == /\ exec[i].present /\ ~Active(i) /\ term[i]="none"
              /\ term'=[term EXCEPT ![i]=State(i)] /\ UNCHANGED <<clock,group,exec,seen,removed>>
Delete(r,recursive) ==
  LET mine == {i \in Ids : exec[i].present /\ exec[i].region=r}
      go == group[r] # "none" /\ (recursive \/ mine={})
  IN /\ group'=IF go THEN [group EXCEPT ![r]="none"] ELSE group
     /\ exec'=IF go THEN [i \in Ids |-> IF i \in mine THEN Absent ELSE exec[i]] ELSE exec
     /\ removed'=IF go THEN [i \in Ids |-> IF i \in mine THEN [by |-> r, of |-> exec[i].region, plain |-> ~recursive] ELSE removed[i]] ELSE removed
     /\ UNCHANGED <<clock,seen,term>>
Next == Tick \/ (\E r \in Regions, m \in BOOLEAN : Create(r,m))
             \/ (\E i \in Ids, r \in Regions, a,v,f,d \in BOOLEAN : Start(i,r,a,v,f,d))
             \/ (\E i \in Ids : Stop(i) \/ Results(i))
             \/ (\E i \in Ids : Observe(i))
             \/ (\E r \in Regions, c \in BOOLEAN : Delete(r,c)) \/ UNCHANGED vars

TypeOK == /\ clock \in 0..MaxClock /\ group \in [Regions -> {"none","plain","managed"}]
          /\ \A i \in Ids : exec[i].at \in 0..MaxClock /\ exec[i].region \in Regions
AdmittedOnly == \A i \in Ids : exec[i].present => exec[i].admitted
ActiveWithinQuota == \A r \in Regions : ActiveIn(r) <= Quota
RowsOnlyWhenSucceeded == \A i \in Ids : (exec[i].present /\ seen[i]="rows") => (State(i)="SUCCEEDED" /\ exec[i].result)
CancelledHasNoResult == \A i \in Ids : (exec[i].present /\ exec[i].cancelled) => ~exec[i].result
FailedHasNoResult == \A i \in Ids : (exec[i].present /\ ~exec[i].ok) => ~exec[i].result
TerminalStable == \A i \in Ids : (exec[i].present /\ term[i] # "none") => State(i)=term[i]
NoOrphans == \A i \in Ids : exec[i].present => group[exec[i].region]="managed"
OwnRegionRemoval == \A i \in Ids : removed[i].by=removed[i].of
PlainDeleteOnlyEmpty == \A i \in Ids : ~removed[i].plain
=============================================================================
