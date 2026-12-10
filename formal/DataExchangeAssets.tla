------------------------- MODULE DataExchangeAssets -------------------------
EXTENDS Naturals
VARIABLES final, wasFinal, frozen, assets, before, job, src, taken, held, d1, d2, permit, wrote, peer
vars == <<final,wasFinal,frozen,assets,before,job,src,taken,held,d1,d2,permit,wrote,peer>>
Cap == 1
Init == /\ final=FALSE /\ wasFinal=FALSE /\ frozen=0 /\ assets=0 /\ before=0 /\ job="WAITING"
        /\ src=1 /\ taken=0 /\ held=0 /\ d1=0 /\ d2=0 /\ permit=TRUE /\ wrote=FALSE /\ peer=0

Import(present,allow,fits,durable) ==
  LET ok == present /\ allow /\ fits /\ assets < Cap /\ ~final
  IN /\ before'=assets
     /\ job'=IF ~durable THEN "WAITING" ELSE IF ok THEN "COMPLETED" ELSE "ERROR"
     /\ assets'=IF ok /\ durable THEN assets+1 ELSE assets
     /\ taken'=IF ok /\ durable THEN src ELSE taken
     /\ held'=IF ok /\ durable THEN src ELSE held
     /\ UNCHANGED <<final,wasFinal,frozen,src,d1,d2,permit,wrote,peer>>

SourceChange == /\ src'=2 /\ UNCHANGED <<final,wasFinal,frozen,assets,before,job,taken,held,d1,d2,permit,wrote,peer>>

Finalize == /\ final'=TRUE /\ wasFinal'=TRUE /\ frozen'=assets
            /\ UNCHANGED <<assets,before,job,src,taken,held,d1,d2,permit,wrote,peer>>

Reopen == /\ final'=final
          /\ UNCHANGED <<wasFinal,frozen,assets,before,job,src,taken,held,d1,d2,permit,wrote,peer>>

Export(a1,a2,durable) ==
  LET ok == assets > 0 /\ a1 /\ a2 /\ durable
  IN /\ d1'=IF ok THEN held ELSE d1
     /\ d2'=IF ok THEN held ELSE d2
     /\ permit'=(a1 /\ a2)
     /\ wrote'=ok
     /\ UNCHANGED <<final,wasFinal,frozen,assets,before,job,src,taken,held,peer>>

Next == (\E p,a,f,d \in BOOLEAN : Import(p,a,f,d)) \/ SourceChange \/ Finalize \/ Reopen
        \/ (\E a,b,d \in BOOLEAN : Export(a,b,d)) \/ UNCHANGED vars

TypeOK == /\ final \in BOOLEAN /\ wasFinal \in BOOLEAN /\ assets \in 0..Cap /\ before \in 0..Cap
          /\ job \in {"WAITING","COMPLETED","ERROR"} /\ held \in 0..2 /\ d1 \in 0..2 /\ d2 \in 0..2
FailedJobStoresNothing == job \in {"WAITING","ERROR"} => assets=before
CompletedAddsOne == job="COMPLETED" => assets=before+1
SnapshotKeepsBytes == assets>0 => held=taken
FinalizedReadOnly == final => assets=frozen
FinalIsSticky == wasFinal => final
ExportAtomic == d1=d2
ExportCopiesAsset == d1#0 => d1=held
DeniedExportWritesNothing == wrote => permit
PeerRegionFrame == peer=0
=============================================================================
