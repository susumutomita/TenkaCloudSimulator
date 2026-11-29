------------------------- MODULE MigrationHubTracking -------------------------
EXTENDS Naturals, Sequences
\* Both team schedules execute independently. The two server IDs share one
\* application's membership. Its host/task relation is a separate fact.
Teams == {1,2}
Hosts == {"web","db"}
Empty == [source |-> FALSE, hosts |-> {}, members |-> {}, stream |-> FALSE,
          task |-> FALSE, link |-> "", appReport |-> 0, history |-> <<>>]
Advance(k,r) ==
 CASE k=0 -> [r EXCEPT !.source=TRUE]
 [] k=1 -> [r EXCEPT !.hosts=Hosts, !.members=Hosts]
 [] k=2 -> [r EXCEPT !.stream=TRUE]
 [] k=3 -> [r EXCEPT !.task=TRUE]
 [] k=4 -> [r EXCEPT !.link="web"]
 [] k=5 -> [r EXCEPT !.history=Append(@,35)]
 [] k=6 -> [r EXCEPT !.appReport=1]
 [] k=7 -> [r EXCEPT !.history=Append(@,100)]
 [] k=8 -> [r EXCEPT !.appReport=2]
 [] k=9 -> [r EXCEPT !.link=""]
 [] k=10 -> [r EXCEPT !.link="db"]
 [] k=11 -> [r EXCEPT !.hosts={}, !.members={}, !.appReport=0, !.link=""]
 [] k=12 -> [r EXCEPT !.stream=FALSE, !.task=FALSE, !.history= <<>>]
 [] k=13 -> [r EXCEPT !.source=FALSE]
 [] OTHER -> r
VARIABLES stages,records,unchanged,peerFrame,disclosed
vars == <<stages,records,unchanged,peerFrame,disclosed>>
Init == /\ stages=[t \in Teams |-> 0] /\ records=[t \in Teams |-> Empty]
        /\ unchanged=TRUE /\ peerFrame=TRUE /\ disclosed=FALSE
Apply(t,owner,s3,valid,commit,dry) ==
 LET k == stages[t]
     inputOK == k#1 \/ (s3 /\ valid)
     admitted == owner /\ inputOK /\ commit /\ ~dry /\ k<14
     next == IF admitted THEN [records EXCEPT ![t]=Advance(k,@)] ELSE records
 IN /\ records'=next /\ stages'=IF admitted THEN [stages EXCEPT ![t]=@+1] ELSE stages
    /\ unchanged'=IF ~owner \/ ((~s3 \/ ~valid) /\ k=1) \/ ~commit \/ dry THEN next=records ELSE TRUE
    /\ peerFrame'=\A p \in Teams\{t}: next[p]=records[p]
    /\ UNCHANGED disclosed
RepeatedReport(t,stamp) ==
 LET r == records[t]
     accept == stamp>2
 IN /\ stages[t] \in 8..12 /\ stamp \in {1,2}
    /\ records'=[records EXCEPT ![t].history=IF accept THEN Append(@,0) ELSE @]
    /\ UNCHANGED <<stages,unchanged,peerFrame,disclosed>>
Observe(t,owner) ==
 /\ disclosed'=(~owner /\ (IF owner THEN records[t].link ELSE "")#"")
 /\ UNCHANGED <<stages,records,unchanged,peerFrame>>
Next == \/ \E t \in Teams,owner \in BOOLEAN,s3 \in BOOLEAN,valid \in BOOLEAN,commit \in BOOLEAN,dry \in BOOLEAN:
             Apply(t,owner,s3,valid,commit,dry)
        \/ \E t \in Teams,s \in {1,2}: RepeatedReport(t,s)
        \/ \E t \in Teams,o \in BOOLEAN: Observe(t,o)
TypeOK == /\ stages \in [Teams -> 0..14] /\ unchanged \in BOOLEAN /\ peerFrame \in BOOLEAN /\ disclosed \in BOOLEAN
RefusalFrame == unchanged
PeerFrame == peerFrame
NoForeignRead == ~disclosed
ActualInventory == \A t \in Teams: stages[t] \in 2..11 => records[t].source /\ records[t].hosts=Hosts /\ records[t].members=Hosts
LinksRequireInventory == \A t \in Teams: records[t].link#"" => records[t].task /\ records[t].link \in records[t].hosts /\ records[t].link \in records[t].members
History == \A t \in Teams:
 /\ (stages[t] \in 6..7 => records[t].history= <<35>>)
 /\ (stages[t] \in 8..12 => records[t].history= <<35,100>>)
ReportedApplication == \A t \in Teams: records[t].appReport=(IF stages[t] \in 7..8 THEN 1 ELSE IF stages[t] \in 9..11 THEN 2 ELSE 0)
ImportCleanup == \A t \in Teams: stages[t]=12 => records[t].source /\ records[t].task /\ records[t].stream /\ records[t].hosts={} /\ records[t].members={} /\ records[t].link=""
PositiveOperations == \A t \in Teams:
 /\ (stages[t] \in 1..13 => records[t].source)
 /\ (stages[t] \in 3..12 => records[t].stream)
 /\ (stages[t] \in 4..12 => records[t].task)
 /\ (stages[t] \in 5..9 => records[t].link="web")
 /\ (stages[t]=10 => records[t].link="")
 /\ (stages[t]=11 => records[t].link="db")
Cleanup == \A t \in Teams: stages[t]=14 => records[t]=Empty
====
