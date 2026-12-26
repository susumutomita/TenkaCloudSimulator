--------------------------- MODULE SupplyChainLake ---------------------------
EXTENDS Naturals, FiniteSets
\* One dataset, one flow that reads two files in the order of their puts, and
\* one event of two records that a client sends twice with one token. Any file,
\* and the second record of the event, may be wrong; the author of the flow can
\* lose the right to read. A run reads its file first and stores it later in a
\* transaction of its own, so everything else can happen in between: held is
\* what it has read. The simulator can stop inside a transaction: tx is the work
\* that is not committed, saved what a restart finds.
VARIABLES good, puts, allowed, saved, tx, stage, permitted, held
vars == <<good, puts, allowed, saved, tx, stage, permitted, held>>
Files == 1..2
EventRows == {<<"event",1>>, <<"event",2>>}
Row == EventRows \cup {<<"file",n>> : n \in Files}
Runs == Files \X {"ok","failed"}
None == [file |-> 0, loads |-> FALSE]
State == [dataset: BOOLEAN, flow: BOOLEAN, position: 0..2, rows: SUBSET Row, runs: SUBSET Runs, token: BOOLEAN, stores: 0..2]
Init == /\ good \in [event: BOOLEAN, file: [Files -> BOOLEAN]] /\ puts=0 /\ allowed=TRUE /\ stage="idle" /\ permitted={} /\ held=None
        /\ saved=[dataset |-> TRUE, flow |-> TRUE, position |-> 0, rows |-> {}, runs |-> {}, token |-> FALSE, stores |-> 0]
        /\ tx=saved
Put == /\ puts<2 /\ puts'=puts+1 /\ UNCHANGED <<good,allowed,saved,tx,stage,permitted,held>>
Revoke == /\ allowed /\ allowed'=FALSE /\ UNCHANGED <<good,puts,saved,tx,stage,permitted,held>>
Commit(next) == /\ saved'=next /\ tx'=next /\ stage'="idle"
\* A run reads the next put with the rights of that moment.
RunRead == /\ stage="idle" /\ held=None /\ saved.flow /\ saved.position<puts
           /\ LET n==saved.position+1 IN
              /\ held'=[file |-> n, loads |-> good.file[n] /\ allowed]
              /\ permitted'=IF allowed THEN permitted \cup {n} ELSE permitted
           /\ UNCHANGED <<good,puts,allowed,saved,tx,stage>>
\* It takes the put in the transaction that stores the file or its failure. A run
\* whose flow is gone stores nothing.
RunBegin == /\ stage="idle" /\ held#None
            /\ IF saved.flow THEN tx'=[saved EXCEPT !.position=held.file] /\ stage'="run" /\ saved'=saved /\ UNCHANGED held
                             ELSE held'=None /\ UNCHANGED <<saved,tx,stage>>
            /\ UNCHANGED <<good,puts,allowed,permitted>>
RunEnd == /\ stage="run" /\ held'=None
          /\ LET n==held.file IN
             IF held.loads /\ tx.dataset
             THEN Commit([tx EXCEPT !.rows=(@ \cap EventRows) \cup {<<"file",n>>}, !.runs=@ \cup {<<n,"ok">>}])
             ELSE Commit([tx EXCEPT !.runs=@ \cup {<<n,"failed">>}])
          /\ UNCHANGED <<good,puts,allowed,permitted>>
\* An event stores its first record, then the second or neither.
SendBegin == /\ stage="idle" /\ saved.dataset /\ ~saved.token
             /\ tx'=[saved EXCEPT !.token=TRUE, !.rows=@ \cup {<<"event",1>>}] /\ stage'="send"
             /\ UNCHANGED <<good,puts,allowed,saved,permitted,held>>
SendEnd == /\ stage="send"
           /\ IF good.event THEN Commit([tx EXCEPT !.rows=@ \cup EventRows, !.stores=@+1])
                            ELSE Commit([tx EXCEPT !.rows=@ \ EventRows])
           /\ UNCHANGED <<good,puts,allowed,permitted,held>>
DeleteDataset == /\ stage="idle" /\ saved.dataset /\ Commit([saved EXCEPT !.dataset=FALSE, !.rows={}])
                 /\ UNCHANGED <<good,puts,allowed,permitted,held>>
DeleteFlow == /\ stage="idle" /\ saved.flow /\ Commit([saved EXCEPT !.flow=FALSE, !.runs={}])
              /\ UNCHANGED <<good,puts,allowed,permitted,held>>
Stop == /\ (stage#"idle" \/ held#None) /\ tx'=saved /\ stage'="idle" /\ held'=None /\ UNCHANGED <<good,puts,allowed,saved,permitted>>
Next == Put \/ Revoke \/ RunRead \/ RunBegin \/ RunEnd \/ SendBegin \/ SendEnd \/ DeleteDataset \/ DeleteFlow \/ Stop \/ UNCHANGED vars
TypeOK == /\ good \in [event: BOOLEAN, file: [Files -> BOOLEAN]] /\ puts \in 0..2 /\ allowed \in BOOLEAN /\ saved \in State /\ tx \in State
          /\ stage \in {"idle","run","send"} /\ permitted \subseteq Files /\ held \in [file: 0..2, loads: BOOLEAN]
RunAfterPut == saved.position<=puts
EventWhole == Cardinality(saved.rows \cap EventRows) \in {0,2}
TokenStoresOnce == saved.stores<=1
OneRunPerPut == saved.flow => \A n \in Files: Cardinality({r \in saved.runs: r[1]=n}) = (IF n<=saved.position THEN 1 ELSE 0)
FailedRunStoresNothing == saved.flow => \A n \in Files: <<n,"failed">> \in saved.runs => <<"file",n>> \notin saved.rows
RightsAtEveryRun == \A n \in Files: <<"file",n>> \in saved.rows => n \in permitted
NothingLeftBehind == (~saved.dataset => saved.rows={}) /\ (~saved.flow => saved.runs={})
=============================================================================
