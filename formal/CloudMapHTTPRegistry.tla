------------------------ MODULE CloudMapHTTPRegistry ------------------------
EXTENDS Naturals
Teams == {1,2}
Ops == {"register","deregister","health","discover","delete"}
VARIABLES actor, owner, serviceGrant, namespaceGrant, exists, op, initial,
          phase, canceled, records, receipts, revision, health, pending, answer
vars == <<actor, owner, serviceGrant, namespaceGrant, exists, op, initial,
          phase, canceled, records, receipts, revision, health, pending, answer>>
Peer == 3-owner
InitialRows == [t \in Teams |-> IF t=owner THEN initial ELSE TRUE]
CanRead == actor=owner /\ serviceGrant /\ namespaceGrant /\ exists
CanChange == actor=owner /\ serviceGrant /\ exists /\ ~canceled
ValidWrite == CanChange /\ (op="register" \/ (op="deregister" /\ initial))
ValidHealth == CanChange /\ op="health" /\ initial
Init == /\ actor \in Teams /\ owner \in Teams /\ op \in Ops
        /\ serviceGrant \in BOOLEAN /\ namespaceGrant \in BOOLEAN
        /\ initial \in BOOLEAN /\ exists \in BOOLEAN /\ canceled \in BOOLEAN
        /\ phase="begin" /\ records=InitialRows /\ receipts=0 /\ revision=1
        /\ health="healthy" /\ pending=FALSE /\ answer=FALSE
Fixed == <<actor,owner,serviceGrant,namespaceGrant,exists,op,initial,canceled>>
Stage == /\ phase="begin" /\ phase'="staged"
         /\ UNCHANGED <<Fixed,records,receipts,revision,health,pending,answer>>
CanPublish == actor=owner /\ serviceGrant /\ exists /\ ~canceled
Finish == /\ phase="staged" /\ phase'="committed" /\ UNCHANGED Fixed
          /\ LET memberWrite == CanPublish /\ (op="register" \/ (op="deregister" /\ initial))
                 healthWrite == CanPublish /\ op="health" /\ initial
             IN /\ records'=IF memberWrite THEN [records EXCEPT ![owner]=(op="register")] ELSE records
                /\ receipts'=IF memberWrite THEN 1 ELSE 0
                /\ revision'=IF memberWrite THEN 2 ELSE revision
                /\ pending'=healthWrite /\ health'=health
                /\ answer'=IF op="discover" THEN actor=owner /\ serviceGrant /\ namespaceGrant /\ exists /\ initial
                            ELSE IF op="delete" THEN CanPublish /\ ~initial ELSE FALSE
Tick == /\ phase="committed" /\ phase'="later"
        /\ health'=(IF pending THEN "unhealthy" ELSE health) /\ pending'=FALSE
        /\ UNCHANGED <<Fixed,records,receipts,revision,answer>>
RestartReplay == /\ phase="later" /\ phase'="replayed"
                 /\ UNCHANGED <<Fixed,records,receipts,revision,health,pending,answer>>
Next == Stage \/ Finish \/ Tick \/ RestartReplay
Spec == Init /\ [][Next]_vars
TypeOK == /\ phase \in {"begin","staged","committed","later","replayed"}
          /\ records \in [Teams -> BOOLEAN] /\ receipts \in 0..2 /\ revision \in 1..3
          /\ health \in {"healthy","unhealthy"} /\ pending \in BOOLEAN /\ answer \in BOOLEAN
InvisibleStage == phase \in {"begin","staged"} => records=InitialRows /\ receipts=0 /\ revision=1 /\ ~answer
PeerIdentity == records[Peer]=TRUE
Published == phase \in {"committed","later","replayed"}
RegisteredState == Published => records[owner]=(IF ValidWrite THEN op="register" ELSE initial)
AtomicReceipt == Published => receipts=(IF ValidWrite THEN 1 ELSE 0)
DiscoveryRevision == Published => revision=(IF ValidWrite THEN 2 ELSE 1)
ScopedDiscovery == Published /\ op="discover" => answer=(CanRead /\ initial)
ParentDeletion == Published /\ op="delete" => answer=(CanChange /\ ~initial)
DelayedHealth == /\ phase="committed" => health="healthy" /\ pending=ValidHealth
                 /\ phase \in {"later","replayed"} => health=(IF ValidHealth THEN "unhealthy" ELSE "healthy") /\ ~pending
==============================================================================
