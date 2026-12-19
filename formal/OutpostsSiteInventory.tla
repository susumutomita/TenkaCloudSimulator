---------------------- MODULE OutpostsSiteInventory ----------------------
EXTENDS Naturals
VARIABLES phase, st, prior, rg, op, permit, shown, after, seen, answer, asked, askAuth, listed
vars == <<phase,st,prior,rg,op,permit,shown,after,seen,answer,asked,askAuth,listed>>
inv == <<answer,asked,askAuth,listed>>
Regions == {"a","b"}
Site == [site |-> "present", outpost |-> "none", city |-> "none", assets |-> 0]
Operations == {"createOutpost","deleteSite","updateAddress"}
Total == 3
PhaseSet == {"ready","finished","seen"}
Init == /\ phase="ready" /\ st=[r \in Regions |-> Site] /\ prior=st /\ rg="a" /\ op="none"
        /\ permit=FALSE /\ shown="none" /\ after=0 /\ seen={}
        /\ answer="none" /\ asked="a" /\ askAuth="allow" /\ listed=0

Change(r,k,auth,valid,durable) ==
  LET s == st[r]
      guard == CASE k="createOutpost" -> s.site="present" /\ s.outpost="none"
                 [] k="deleteSite" -> s.site="present" /\ s.outpost="none"
                 [] OTHER -> s.site="present"
      ok == auth="allow" /\ valid /\ durable /\ guard
      next == CASE k="createOutpost" -> [s EXCEPT !.outpost="bound"]
                [] k="deleteSite" -> [s EXCEPT !.site="absent", !.city="none"]
                [] OTHER -> [s EXCEPT !.city="b"]
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=st /\ rg'=r /\ op'=k
     /\ permit'=(guard /\ durable /\ valid /\ auth="allow")
     /\ st'=IF ok THEN [st EXCEPT ![r]=next] ELSE st
     /\ answer'="none" /\ UNCHANGED <<shown,after,seen,asked,askAuth,listed>>

Read == /\ phase="finished" /\ phase'="seen" /\ shown'=st[rg].city /\ op'="read"
        /\ UNCHANGED <<st,prior,rg,permit,after,seen>> /\ UNCHANGED inv
Reopen == /\ phase="finished" /\ phase'="ready" /\ prior'=st
          /\ UNCHANGED <<st,rg,op,permit,shown,after,seen>> /\ UNCHANGED inv
Page(limit) == LET items == {i \in 1..Total : i > after /\ i <= after + limit}
               IN /\ items # {} /\ seen'=seen \cup items /\ after'=after + limit
                  /\ UNCHANGED <<phase,st,prior,rg,op,permit,shown>> /\ UNCHANGED inv
\* ListAssets or ListAssetInstances in Region r: authorization first, then the
\* Outpost of that Region, then its stored inventory, which no action fills.
Inventory(r,a) == /\ asked'=r /\ askAuth'=a
                  /\ answer'=IF a#"allow" THEN "denied" ELSE IF st[r].outpost="bound" THEN "listed" ELSE "notfound"
                  /\ listed'=IF a="allow" /\ st[r].outpost="bound" THEN st[r].assets ELSE 0
                  /\ UNCHANGED <<phase,st,prior,rg,op,permit,shown,after,seen>>
Next == (\E r \in Regions, k \in Operations, a \in {"allow","deny","implicit"}, v,d \in BOOLEAN : Change(r,k,a,v,d))
        \/ (\E r \in Regions, a \in {"allow","deny","implicit"} : Inventory(r,a))
        \/ Read \/ Reopen \/ (\E l \in 1..2 : Page(l)) \/ UNCHANGED vars
TypeOK == /\ phase \in PhaseSet /\ answer \in {"none","denied","notfound","listed"} /\ listed \in Nat /\ permit \in BOOLEAN /\ after \in 0..4 /\ rg \in Regions
          /\ \A r \in Regions : st[r].site \in {"present","absent"}
OutpostNeedsSite == \A r \in Regions : st[r].outpost="bound" => st[r].site="present"
FailedWriteFrame == (phase="finished" /\ ~permit) => st=prior
ReadMatchesStored == phase="seen" => shown=st[rg].city
PagesCoverOnce == seen = {i \in 1..Total : i <= after}
InventoryAfterAuthorization == askAuth#"allow" => answer \in {"none","denied"}
InventoryMatchesOutpost == /\ answer="listed" => st[asked].outpost="bound"
                           /\ answer="notfound" => st[asked].outpost="none"
InventoryHoldsStoredAssets == listed = IF answer="listed" THEN st[asked].assets ELSE 0
RegionFrame == phase \in {"finished","seen"} => \A r \in Regions \ {rg} : st[r]=prior[r]
==========================================================================
