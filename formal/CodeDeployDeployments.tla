----------------------- MODULE CodeDeployDeployments -----------------------
EXTENDS Naturals
CONSTANTS Groups, Ids, MaxClock, MaxMade
VARIABLES clock, exists, made, dep, prior, permit, final, req
vars == <<clock,exists,made,dep,prior,permit,final,req>>
None == MaxClock + 1
StartAfter == 1
FailAfter == 2
Absent == [live |-> FALSE, group |-> CHOOSE g \in Groups : TRUE, gen |-> 0, created |-> 0, stopped |-> None, ask |-> "unset"]
Status(d,c) == IF d.stopped # None THEN "Stopped"
               ELSE IF c < d.created + StartAfter THEN "Created"
               ELSE IF c < d.created + FailAfter THEN "InProgress" ELSE "Failed"
Active(d,c) == d.live /\ Status(d,c) \in {"Created","InProgress"}
Busy(g) == \E j \in Ids : dep[j].group = g /\ Active(dep[j],clock)
Settle(next,time) == [i \in Ids |->
  IF next[i].live /\ Status(next[i],time) \in {"Failed","Stopped"}
  THEN (IF dep[i].live /\ final[i] # "none" THEN final[i] ELSE Status(next[i],time)) ELSE "none"]

Init == /\ clock = 0 /\ exists = [g \in Groups |-> FALSE] /\ made = [g \in Groups |-> 0]
        /\ dep = [i \in Ids |-> Absent] /\ prior = <<exists,dep>> /\ permit = TRUE
        /\ final = [i \in Ids |-> "none"] /\ req = [i \in Ids |-> "unset"]

CreateGroup(g,allowed) ==
  LET ok == allowed /\ ~exists[g]
  IN /\ made[g] < MaxMade /\ prior' = <<exists,dep>> /\ permit' = (allowed /\ ~exists[g])
     /\ exists' = IF ok THEN [exists EXCEPT ![g] = TRUE] ELSE exists
     /\ made' = IF ok THEN [made EXCEPT ![g] = @ + 1] ELSE made
     /\ UNCHANGED <<clock,dep,final,req>>

DeleteGroup(g,allowed) ==
  LET ok == allowed /\ exists[g]
      next == IF ok THEN [i \in Ids |-> IF dep[i].group = g THEN Absent ELSE dep[i]] ELSE dep
  IN /\ prior' = <<exists,dep>> /\ permit' = (allowed /\ exists[g])
     /\ exists' = IF ok THEN [exists EXCEPT ![g] = FALSE] ELSE exists
     /\ dep' = next /\ final' = Settle(next,clock)
     /\ UNCHANGED <<clock,made,req>>

CreateDeployment(i,g,allowed) ==
  LET ok == allowed /\ exists[g] /\ ~Busy(g)
      next == IF ok THEN [dep EXCEPT ![i] = [live |-> TRUE, group |-> g, gen |-> made[g], created |-> clock, stopped |-> None, ask |-> "unset"]] ELSE dep
  IN /\ ~dep[i].live /\ prior' = <<exists,dep>> /\ permit' = (allowed /\ exists[g] /\ ~Busy(g))
     /\ dep' = next /\ final' = Settle(next,clock)
     /\ req' = IF ok THEN [req EXCEPT ![i] = "unset"] ELSE req
     /\ UNCHANGED <<clock,exists,made>>

Stop(i,allowed,ask) ==
  LET ok == allowed /\ Active(dep[i],clock)
      next == IF ok THEN [dep EXCEPT ![i].stopped = clock, ![i].ask = ask] ELSE dep
  IN /\ prior' = <<exists,dep>> /\ permit' = (allowed /\ Active(dep[i],clock))
     /\ dep' = next /\ final' = Settle(next,clock)
     /\ req' = IF ok THEN [req EXCEPT ![i] = ask] ELSE req
     /\ UNCHANGED <<clock,exists,made>>

Tick == /\ clock < MaxClock /\ clock' = clock + 1 /\ prior' = <<exists,dep>> /\ permit' = TRUE
        /\ final' = Settle(dep,clock + 1) /\ UNCHANGED <<exists,made,dep,req>>

Next == \/ \E g \in Groups, a \in BOOLEAN : CreateGroup(g,a) \/ DeleteGroup(g,a)
        \/ \E i \in Ids, g \in Groups, a \in BOOLEAN : CreateDeployment(i,g,a)
        \/ \E i \in Ids, a \in BOOLEAN, k \in {"unset","yes","no"} : Stop(i,a,k)
        \/ Tick \/ UNCHANGED vars

TypeOK == /\ clock \in 0..MaxClock /\ permit \in BOOLEAN
          /\ \A i \in Ids : Status(dep[i],clock) \in {"Created","InProgress","Failed","Stopped"}
RefusedCallFrame == ~permit => <<exists,dep>> = prior
OneActivePerGroup == \A i,j \in Ids : (Active(dep[i],clock) /\ Active(dep[j],clock) /\ dep[i].group = dep[j].group) => i = j
NoOrphanDeployment == \A i \in Ids : dep[i].live => (exists[dep[i].group] /\ dep[i].gen = made[dep[i].group])
CompletionIsFinal == \A i \in Ids : (dep[i].live /\ final[i] # "none") => Status(dep[i],clock) = final[i]
StopRequestRecorded == \A i \in Ids : dep[i].live => dep[i].ask = req[i]
=============================================================================
