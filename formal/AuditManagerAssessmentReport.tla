-------------------- MODULE AuditManagerAssessmentReport --------------------
EXTENDS Naturals, FiniteSets
VARIABLES a, day, prior, permit, op
vars == <<a,day,prior,permit,op>>
Evidence == 1..2
Quota == 1
Days == 0..2
Kinds == {"import","select","deselect","deactivate","activate","report"}
Fresh == [status |-> "ACTIVE", stored |-> {}, selected |-> {}, today |-> 0, report |-> "none",
          object |-> {}, bucket |-> 0, made |-> 0, closed |-> FALSE, frozen |-> {}]
Init == a=Fresh /\ day=0 /\ prior=Fresh /\ permit=TRUE /\ op="none"

Allowed(r,d,s) == r="home" /\ d="allow" /\ s
Guard(k,e) == CASE k="import" -> a.status="ACTIVE" /\ e \notin a.stored /\ a.today < Quota
                [] k="select" -> e \in a.stored
                [] k="deselect" -> e \in a.stored
                [] k="deactivate" -> TRUE
                [] k="activate" -> a.status="ACTIVE"
                [] OTHER -> a.selected # {}
Effect(k,e,b) == CASE k="import" -> [a EXCEPT !.stored=@ \cup {e}, !.today=@+1]
                   [] k="select" -> [a EXCEPT !.selected=@ \cup {e}]
                   [] k="deselect" -> [a EXCEPT !.selected=@ \ {e}]
                   [] k="deactivate" -> [a EXCEPT !.status="INACTIVE", !.closed=TRUE, !.frozen=IF a.closed THEN a.frozen ELSE a.stored]
                   [] k="activate" -> [a EXCEPT !.status="ACTIVE"]
                   [] OTHER -> IF b THEN [a EXCEPT !.report="COMPLETE", !.object=a.selected, !.bucket=@+1, !.made=@+1]
                               ELSE [a EXCEPT !.report="FAILED", !.made=@+1]
Request(k,e,r,d,s,b) ==
  LET ok == r="home" /\ d="allow" /\ s /\ Guard(k,e)
  IN /\ (k="report" => a.made < 2)
     /\ prior'=a /\ op'=k /\ permit'=(Allowed(r,d,s) /\ Guard(k,e))
     /\ a'=IF ok THEN Effect(k,e,b) ELSE a
     /\ UNCHANGED day
Tick == /\ day < 2 /\ day'=day+1 /\ a'=[a EXCEPT !.today=0]
        /\ prior'=a' /\ permit'=TRUE /\ op'="tick"
Next == Tick \/ UNCHANGED vars
        \/ (\E k \in Kinds, e \in Evidence, r \in {"home","peer"}, d \in {"allow","deny","implicit"}, s,b \in BOOLEAN :
               Request(k,e,r,d,s,b))

TypeOK == /\ a.status \in {"ACTIVE","INACTIVE"} /\ a.stored \subseteq Evidence /\ a.selected \subseteq a.stored
          /\ a.report \in {"none","COMPLETE","FAILED"} /\ a.object \subseteq Evidence /\ a.bucket \in 0..2
          /\ a.made \in 0..2 /\ a.closed \in BOOLEAN /\ day \in Days /\ permit \in BOOLEAN
RefusedRequestFrame == ~permit => a=prior
DailyQuota == a.today <= Quota /\ Cardinality(a.stored) <= Quota*(day+1)
InactiveIsFinal == a.closed => a.status="INACTIVE"
InactiveIsReadOnly == a.closed => a.stored=a.frozen
ReportHoldsSelection == (permit /\ op="report" /\ a.report="COMPLETE") =>
                           (a.object=prior.selected /\ a.object # {} /\ a.bucket=prior.bucket+1)
FailedReportLeavesBucket == (permit /\ op="report" /\ a.report="FAILED") =>
                           (a.bucket=prior.bucket /\ a.object=prior.object)
=============================================================================
