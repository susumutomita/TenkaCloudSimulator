--------------------------- MODULE CURReportDelivery ---------------------------
EXTENDS Integers
VARIABLES s, before, last, cause
vars == <<s,before,last,cause>>
State == [live: BOOLEAN, owner: BOOLEAN, source: {1,2}, config: 0..2, displayed: 0..2, csv: 0..3, manifest: 0..3, revision: BOOLEAN, peer: BOOLEAN]
Initial == [live |-> FALSE, owner |-> FALSE, source |-> 1, config |-> 0, displayed |-> 0, csv |-> 0, manifest |-> 0, revision |-> FALSE, peer |-> FALSE]
Issues == {"ok","curDenied","sourceDenied","outputDenied","missingBucket","wrongRegion","badDefinition","cancelled","writeFault"}
Events == {"init","deliver","refusal","workload","foreign","delete","restart","inspect"}
Init == /\ s = Initial /\ before = Initial /\ last = "init" /\ cause = "ok"
Step(e,i,n) == /\ before' = s /\ last' = e /\ cause' = i /\ s' = n
OwnedOrEmpty == (s.csv = 0 /\ s.manifest = 0) \/ s.owner
Deliver(i,choice) ==
  IF i = "ok" /\ OwnedOrEmpty THEN
    Step("deliver",i,[s EXCEPT !.live = TRUE, !.owner = TRUE, !.config = choice, !.csv = s.source, !.manifest = s.source,
                       !.revision = IF s.csv = s.source /\ s.manifest = s.source /\ s.config = choice THEN s.revision ELSE ~s.revision])
  ELSE Step("refusal",i,s)
Workload == Step("workload","ok",[s EXCEPT !.source = IF s.source = 1 THEN 2 ELSE 1])
Foreign == Step("foreign","ok",[s EXCEPT !.manifest = 3, !.owner = FALSE])
Delete == /\ s.live /\ Step("delete","ok",[s EXCEPT !.live = FALSE, !.owner = FALSE, !.config = 0])
Inspect == Step("inspect","ok",[s EXCEPT !.displayed = s.config])
Restart == Step("restart","ok",s)
Next == (\E i \in Issues, choice \in {1,2}: Deliver(i,choice)) \/ Workload \/ Foreign \/ Delete \/ Restart \/ Inspect
Spec == Init /\ [][Next]_vars
TypeOK == /\ s \in State /\ before \in State /\ cause \in Issues /\ last \in Events
AuthorizedDelivery == last = "deliver" => cause = "ok"
RefusalPreservesFrame == last = "refusal" => s = before
NoForeignAdoption == last = "deliver" => (before.csv = 0 /\ before.manifest = 0) \/ before.owner
PublishedFilesAgree == last = "deliver" => s.live /\ s.owner /\ s.csv = before.source /\ s.manifest = s.csv
Reproducible == (last = "deliver" /\ before.csv = before.source /\ before.manifest = before.source /\ s.config = before.config) => s.revision = before.revision
DeleteRetainsFiles == last = "delete" => ~s.live /\ ~s.owner /\ s.csv = before.csv /\ s.manifest = before.manifest /\ s.revision = before.revision
PeerAndWorkloadPreserved == s.peer = before.peer /\ (last # "workload" => s.source = before.source)
ReadLatestDefinition == last = "inspect" => s.displayed = before.config
RestartKeepsDelivery == last = "restart" => s = before
===============================================================================
