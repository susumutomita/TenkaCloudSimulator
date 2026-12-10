---------------------- MODULE OutpostsSiteInventory ----------------------
EXTENDS Naturals
VARIABLES phase, st, prior, op, permit, shown, peer, after, seen
vars == <<phase,st,prior,op,permit,shown,peer,after,seen>>
Baseline == [site |-> "present", outpost |-> "none", city |-> "none", lifecycle |-> "none"]
Operations == {"createOutpost","deleteSite","updateAddress"}
Total == 3
PhaseSet == {"ready","finished","seen"}
Init == /\ phase="ready" /\ st=Baseline /\ prior=Baseline /\ op="none"
        /\ permit=FALSE /\ shown="none" /\ peer=Baseline /\ after=0 /\ seen={}

Change(k,auth,valid,durable) ==
  LET guard == CASE k="createOutpost" -> st.site="present" /\ st.outpost="none"
                 [] k="deleteSite" -> st.site="present" /\ st.outpost="none"
                 [] OTHER -> st.site="present"
      ok == auth="allow" /\ valid /\ durable /\ guard
      next == CASE k="createOutpost" -> [st EXCEPT !.outpost="bound"]
                [] k="deleteSite" -> [st EXCEPT !.site="absent", !.city="none"]
                [] OTHER -> [st EXCEPT !.city="b"]
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=st /\ op'=k
     /\ permit'=(guard /\ durable /\ valid /\ auth="allow") /\ st'=IF ok THEN next ELSE st
     /\ UNCHANGED <<shown,peer,after,seen>>

Read == /\ phase="finished" /\ phase'="seen" /\ shown'=st.city /\ op'="read"
        /\ UNCHANGED <<st,prior,permit,peer,after,seen>>
Reopen == /\ phase="finished" /\ phase'="ready" /\ prior'=st
          /\ UNCHANGED <<st,op,permit,shown,peer,after,seen>>
Page(limit) == LET items == {i \in 1..Total : i > after /\ i <= after + limit}
               IN /\ items # {} /\ seen'=seen \cup items /\ after'=after + limit
                  /\ UNCHANGED <<phase,st,prior,op,permit,shown,peer>>
Next == (\E k \in Operations, a \in {"allow","deny","implicit"}, v,d \in BOOLEAN : Change(k,a,v,d))
        \/ Read \/ Reopen \/ (\E l \in 1..2 : Page(l)) \/ UNCHANGED vars
TypeOK == /\ phase \in PhaseSet /\ permit \in BOOLEAN /\ after \in 0..4 /\ st.site \in {"present","absent"}
OutpostNeedsSite == st.outpost="bound" => st.site="present"
FailedWriteFrame == (phase="finished" /\ ~permit) => st=prior
ReadMatchesStored == phase="seen" => shown=st.city
NoInventedLifecycle == st.lifecycle="none"
PagesCoverOnce == seen = {i \in 1..Total : i <= after}
RegionFrame == peer=Baseline
==========================================================================
