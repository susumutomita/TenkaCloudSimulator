---------------------- MODULE OutpostsSiteInventory ----------------------
EXTENDS Naturals
VARIABLES phase, st, prior, rg, op, permit, shown, after, seen
vars == <<phase,st,prior,rg,op,permit,shown,after,seen>>
Regions == {"a","b"}
Site == [site |-> "present", outpost |-> "none", city |-> "none"]
Operations == {"createOutpost","deleteSite","updateAddress"}
Total == 3
PhaseSet == {"ready","finished","seen"}
Init == /\ phase="ready" /\ st=[r \in Regions |-> Site] /\ prior=st /\ rg="a" /\ op="none"
        /\ permit=FALSE /\ shown="none" /\ after=0 /\ seen={}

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
     /\ UNCHANGED <<shown,after,seen>>

Read == /\ phase="finished" /\ phase'="seen" /\ shown'=st[rg].city /\ op'="read"
        /\ UNCHANGED <<st,prior,rg,permit,after,seen>>
Reopen == /\ phase="finished" /\ phase'="ready" /\ prior'=st
          /\ UNCHANGED <<st,rg,op,permit,shown,after,seen>>
Page(limit) == LET items == {i \in 1..Total : i > after /\ i <= after + limit}
               IN /\ items # {} /\ seen'=seen \cup items /\ after'=after + limit
                  /\ UNCHANGED <<phase,st,prior,rg,op,permit,shown>>
Next == (\E r \in Regions, k \in Operations, a \in {"allow","deny","implicit"}, v,d \in BOOLEAN : Change(r,k,a,v,d))
        \/ Read \/ Reopen \/ (\E l \in 1..2 : Page(l)) \/ UNCHANGED vars
TypeOK == /\ phase \in PhaseSet /\ permit \in BOOLEAN /\ after \in 0..4 /\ rg \in Regions
          /\ \A r \in Regions : st[r].site \in {"present","absent"}
OutpostNeedsSite == \A r \in Regions : st[r].outpost="bound" => st[r].site="present"
FailedWriteFrame == (phase="finished" /\ ~permit) => st=prior
ReadMatchesStored == phase="seen" => shown=st[rg].city
PagesCoverOnce == seen = {i \in 1..Total : i <= after}
RegionFrame == phase \in {"finished","seen"} => \A r \in Regions \ {rg} : st[r]=prior[r]
==========================================================================
