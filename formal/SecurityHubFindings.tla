------------------------- MODULE SecurityHubFindings -------------------------
EXTENDS Naturals
VARIABLES hub, f, peer, phub, pf, ppeer, last
vars == <<hub,f,peer,phub,pf,ppeer,last>>
Values == 0..1
Times == 0..2
None == [present |-> FALSE, upd |-> 0, top |-> 0, prov |-> 0, cust |-> FALSE, wf |-> "NEW"]
Kinds == {"none","enable","disable","import","update","peerImport"}
Init == /\ hub="none" /\ f=None /\ peer=0 /\ phub="none" /\ pf=None /\ ppeer=0
        /\ last=[k |-> "none", u |-> 0, v |-> 0, ok |-> TRUE]
Remember(k,u,v,ok) == /\ phub'=hub /\ pf'=f /\ ppeer'=peer /\ last'=[k |-> k, u |-> u, v |-> v, ok |-> ok]

Enable(ok) == /\ hub # "on" /\ Remember("enable",0,0,ok)
              /\ hub'=(IF ok THEN "on" ELSE hub) /\ UNCHANGED <<f,peer>>
Disable(ok) == /\ hub="on" /\ Remember("disable",0,0,ok)
               /\ hub'=(IF ok THEN "off" ELSE hub) /\ f'=f /\ UNCHANGED peer

\* The provider reports value v with UpdatedAt u.
Import(u,v,ok) ==
  LET taken == ok /\ hub="on"
      fresh == [present |-> TRUE, upd |-> u, top |-> v, prov |-> v, cust |-> FALSE, wf |-> "NEW"]
      newer == [f EXCEPT !.upd=u, !.prov=v, !.top=IF f.cust THEN f.top ELSE v]
  IN /\ Remember("import",u,v,ok)
     /\ f'=(IF ~taken THEN f ELSE IF ~f.present THEN fresh ELSE IF u > f.upd THEN newer ELSE f)
     /\ peer'=peer /\ UNCHANGED hub

\* The customer sets value v and the workflow status.
Update(v,ok) ==
  LET changed == ok /\ hub="on" /\ f.present
  IN /\ Remember("update",0,v,ok)
     /\ f'=(IF changed THEN [f EXCEPT !.top=v, !.cust=TRUE, !.wf="NOTIFIED"] ELSE f)
     /\ UNCHANGED <<hub,peer>>

\* A finding of the other Region, which has its own hub.
PeerImport(v) == /\ Remember("peerImport",0,v,TRUE) /\ peer'=v /\ UNCHANGED <<hub,f>>

Next == (\E ok \in BOOLEAN : Enable(ok) \/ Disable(ok))
        \/ (\E u \in Times, v \in Values, ok \in BOOLEAN : Import(u,v,ok))
        \/ (\E v \in Values, ok \in BOOLEAN : Update(v,ok))
        \/ (\E v \in Values : PeerImport(v)) \/ UNCHANGED vars

Local == last.k \in {"enable","disable","import","update"}
Write == last.k \in {"import","update"}
TypeOK == /\ hub \in {"none","on","off"} /\ last.k \in Kinds /\ peer \in Values
          /\ f.upd \in Times /\ f.top \in Values /\ f.prov \in Values /\ f.wf \in {"NEW","NOTIFIED"}
DeniedFrame == (Local /\ ~last.ok) => (f=pf /\ hub=phub)
HubGate == (Write /\ phub # "on") => f=pf
StaleIgnored == (last.k="import" /\ pf.present /\ last.u <= pf.upd) => f=pf
ProviderRecorded == (last.k="import" /\ last.ok /\ phub="on" /\ (~pf.present \/ last.u > pf.upd)) =>
                       (f.present /\ f.prov=last.v /\ f.upd=last.u)
CustomerShield == (last.k="import" /\ pf.present /\ pf.cust) => (f.top=pf.top /\ f.cust)
WorkflowKept == (last.k="import" /\ pf.present) => f.wf=pf.wf
UpdatedAtKept == last.k="update" => (f.upd=pf.upd /\ f.prov=pf.prov)
DisableKeepsFindings == last.k="disable" => f=pf
RegionFrame == (Local => peer=ppeer) /\ (last.k="peerImport" => (f=pf /\ hub=phub))
=============================================================================
