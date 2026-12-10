------------------------- MODULE FISExperimentFault -------------------------
EXTENDS Naturals, FiniteSets
CONSTANTS Experiments, MaxTime, Quota
VARIABLES now, exp, fault, gen, seen, due, permit, priorExp, priorFault
vars == <<now,exp,fault,gen,seen,due,permit,priorExp,priorFault>>

Outcomes == {"none","run","stopped","failed","skipped"}
NoExp == [outcome |-> "none", start |-> 0, ends |-> 0, gen |-> 0]
NoFault == [on |-> FALSE, gen |-> 0, from |-> 0, to |-> 0]

Running(e) == exp[e].outcome = "run" /\ now < exp[e].ends
Active == Cardinality({e \in Experiments : Running(e)})
Injects(e) == fault[e].on /\ fault[e].gen = gen /\ fault[e].from <= now /\ fault[e].to > now

Init == /\ now = 0 /\ exp = [e \in Experiments |-> NoExp] /\ fault = [e \in Experiments |-> NoFault]
        /\ gen = 1 /\ seen = FALSE /\ due = FALSE /\ permit = TRUE
        /\ priorExp = exp /\ priorFault = fault

Tick == /\ now < MaxTime /\ now' = now + 1
        /\ priorExp' = exp /\ priorFault' = fault /\ permit' = TRUE
        /\ UNCHANGED <<exp,fault,gen,seen,due>>

\* A stream of generation 0 stands for a target ARN that names no stream.
Start(e, allowed, mode, target, d) ==
  LET ok == allowed /\ Active < Quota
      resolved == target = gen
      outcome == IF ~resolved THEN "failed" ELSE IF mode = "skip" THEN "skipped" ELSE "run"
      ends == IF outcome = "run" THEN now + d ELSE now
  IN /\ exp[e].outcome = "none" /\ now + d <= MaxTime
     /\ priorExp' = exp /\ priorFault' = fault /\ permit' = (Active < Quota /\ allowed)
     /\ exp' = IF ok THEN [exp EXCEPT ![e] = [outcome |-> outcome, start |-> now, ends |-> ends, gen |-> target]] ELSE exp
     /\ fault' = IF ok /\ outcome = "run" THEN [fault EXCEPT ![e] = [on |-> TRUE, gen |-> target, from |-> now, to |-> now + d]] ELSE fault
     /\ UNCHANGED <<now,gen,seen,due>>

Stop(e, allowed) ==
  LET ok == allowed /\ Running(e)
  IN /\ exp[e].outcome # "none"
     /\ priorExp' = exp /\ priorFault' = fault /\ permit' = (Running(e) /\ allowed)
     /\ exp' = IF ok THEN [exp EXCEPT ![e].outcome = "stopped", ![e].ends = now] ELSE exp
     /\ fault' = IF ok THEN [fault EXCEPT ![e] = IF fault[e].from >= now THEN NoFault ELSE [fault[e] EXCEPT !.to = now]] ELSE fault
     /\ UNCHANGED <<now,gen,seen,due>>

\* A Kinesis data request reads the fault windows; the experiments say what is due.
Put == /\ seen' = (\E e \in Experiments : Injects(e))
       /\ due' = (\E e \in Experiments : Running(e) /\ exp[e].gen = gen)
       /\ priorExp' = exp /\ priorFault' = fault /\ permit' = TRUE
       /\ UNCHANGED <<now,exp,fault,gen>>

\* Deleting the stream and creating it again gives a new incarnation.
Recreate == /\ gen < 2 /\ gen' = gen + 1 /\ seen' = FALSE /\ due' = FALSE
            /\ priorExp' = exp /\ priorFault' = fault /\ permit' = TRUE
            /\ UNCHANGED <<now,exp,fault>>

Next == Tick \/ Put \/ Recreate
        \/ (\E e \in Experiments, a \in BOOLEAN, m \in {"run","skip"}, t \in {0,1,2}, d \in {1,2} : Start(e,a,m,t,d))
        \/ (\E e \in Experiments, a \in BOOLEAN : Stop(e,a))

TypeOK == /\ now \in 0..MaxTime /\ gen \in 1..2 /\ seen \in BOOLEAN /\ due \in BOOLEAN /\ permit \in BOOLEAN
          /\ \A e \in Experiments : exp[e].outcome \in Outcomes /\ fault[e].on \in BOOLEAN
FaultOnlyWhileRunning == \A e \in Experiments :
  (fault[e].on /\ fault[e].from <= now /\ now < fault[e].to) => Running(e)
RunningInjects == \A e \in Experiments :
  Running(e) => (fault[e].on /\ fault[e].gen = exp[e].gen /\ fault[e].from <= now /\ now < fault[e].to)
ActiveQuota == Active <= Quota
RefusedFrame == ~permit => (exp = priorExp /\ fault = priorFault)
DataPlaneMatches == seen = due
=============================================================================
