-------------------- MODULE SecureBrowserAssociations --------------------
\* WorkSpaces Secure Browser portals and one kind of settings (user settings
\* or network settings; both follow the same rules). A portal holds at most
\* one settings resource of the kind, a settings resource may serve several
\* portals, and both sides are written in one transaction. Every request
\* carries an authorization outcome, a storage/commit outcome (which also
\* covers a canceled request) and the Region it is sent to.
EXTENDS FiniteSets
VARIABLES pl, sl, slot, back, prior, op, outcome, permit, target, region
vars == <<pl,sl,slot,back,prior,op,outcome,permit,target,region>>
Portals == {"p1","p2","p3"}
Settings == {"s1","s2"}
Regions == {"r1","r2"}
Reg == [x \in Portals \cup Settings |-> IF x \in {"p1","p2","s1","s2"} THEN "r1" ELSE "r2"]
None == "none"
Snapshot == [pl |-> pl, sl |-> sl, slot |-> slot, back |-> back]

Init == /\ pl={} /\ sl={} /\ slot=[p \in Portals |-> None] /\ back=[s \in Settings |-> {}]
        /\ prior=[pl |-> {}, sl |-> {}, slot |-> [p \in Portals |-> None], back |-> [s \in Settings |-> {}]]
        /\ op="none" /\ outcome="none" /\ permit=FALSE /\ target=None /\ region="r1"

Record(k,ok,p,t,q) == /\ prior'=Snapshot /\ op'=k /\ outcome'=IF ok THEN "applied" ELSE "refused"
                      /\ permit'=p /\ target'=t /\ region'=q

CreatePortal(a,d,p,q) ==
  LET createOk == a /\ d /\ p \notin pl /\ Reg[p]=q
  IN /\ pl'=IF createOk THEN pl \cup {p} ELSE pl
     /\ UNCHANGED <<sl,slot,back>>
     /\ Record("createPortal", createOk, a /\ d, p, q)

CreateSettings(a,d,s,q) ==
  LET createOk == a /\ d /\ s \notin sl /\ Reg[s]=q
  IN /\ sl'=IF createOk THEN sl \cup {s} ELSE sl
     /\ UNCHANGED <<pl,slot,back>>
     /\ Record("createSettings", createOk, a /\ d, s, q)

Associate(a,d,p,s,q) ==
  LET found == p \in pl /\ s \in sl /\ Reg[p]=q /\ Reg[s]=q
      free == slot[p]=None \/ slot[p]=s
      associateOk == a /\ d /\ found /\ free
  IN /\ slot'=IF associateOk THEN [slot EXCEPT ![p]=s] ELSE slot
     /\ back'=IF associateOk THEN [back EXCEPT ![s]=@ \cup {p}] ELSE back
     /\ UNCHANGED <<pl,sl>>
     /\ Record("associate", associateOk, a /\ d, p, q)

Disassociate(a,d,p,q) ==
  LET disassociateOk == a /\ d /\ p \in pl /\ Reg[p]=q /\ slot[p] # None
  IN /\ slot'=IF disassociateOk THEN [slot EXCEPT ![p]=None] ELSE slot
     /\ back'=IF disassociateOk THEN [back EXCEPT ![slot[p]]=@ \ {p}] ELSE back
     /\ UNCHANGED <<pl,sl>>
     /\ Record("disassociate", disassociateOk, a /\ d, p, q)

DeletePortal(a,d,p,q) ==
  LET deleteOk == a /\ d /\ p \in pl /\ Reg[p]=q
  IN /\ pl'=IF deleteOk THEN pl \ {p} ELSE pl
     /\ slot'=IF deleteOk THEN [slot EXCEPT ![p]=None] ELSE slot
     /\ back'=IF deleteOk /\ slot[p] # None THEN [back EXCEPT ![slot[p]]=@ \ {p}] ELSE back
     /\ UNCHANGED sl
     /\ Record("deletePortal", deleteOk, a /\ d, p, q)

DeleteSettings(a,d,s,q) ==
  LET deleteOk == a /\ d /\ s \in sl /\ Reg[s]=q /\ back[s]={}
  IN /\ sl'=IF deleteOk THEN sl \ {s} ELSE sl
     /\ UNCHANGED <<pl,slot,back>>
     /\ Record("deleteSettings", deleteOk, a /\ d, s, q)

Next == \E a,d \in BOOLEAN, q \in Regions :
          \/ \E p \in Portals : CreatePortal(a,d,p,q) \/ Disassociate(a,d,p,q) \/ DeletePortal(a,d,p,q)
          \/ \E s \in Settings : CreateSettings(a,d,s,q) \/ DeleteSettings(a,d,s,q)
          \/ \E p \in Portals, s \in Settings : Associate(a,d,p,s,q)

TypeOK == /\ pl \subseteq Portals /\ sl \subseteq Settings
          /\ slot \in [Portals -> Settings \cup {None}] /\ back \in [Settings -> SUBSET Portals]
          /\ permit \in BOOLEAN /\ outcome \in {"none","applied","refused"}
\* A denied, failed or canceled request changes nothing.
FailedWriteFrame == ~permit => Snapshot=prior
\* A request changes only resources of its own Region.
RegionFrame == \A x \in Portals : Reg[x] # region => slot[x]=prior.slot[x] /\ ((x \in pl) = (x \in prior.pl))
\* Associating never replaces the settings a portal already holds.
NoReplacement == op="associate" => \A p \in Portals : prior.slot[p] # None => slot[p]=prior.slot[p]
\* Settings a portal uses are never deleted.
SettingsInUseKept == \A p \in Portals : slot[p] # None => slot[p] \in sl
\* A deleted or absent portal names no settings and is named by none.
DeleteReleases == \A p \in Portals : p \notin pl => slot[p]=None /\ \A s \in Settings : p \notin back[s]
\* The portal side and the settings side always agree.
BothSidesAgree == \A p \in Portals, s \in Settings : (slot[p]=s) <=> (p \in back[s])
\* Associated resources share a Region.
SameRegion == \A p \in Portals : slot[p] # None => Reg[slot[p]]=Reg[p]
==========================================================================
