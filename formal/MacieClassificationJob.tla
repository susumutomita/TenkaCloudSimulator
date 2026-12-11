------------------------ MODULE MacieClassificationJob ------------------------
EXTENDS Naturals, FiniteSets
VARIABLES jobs, findings, tokens, clock, phase, prior, permit, made, shown
vars == <<jobs,findings,tokens,clock,phase,prior,permit,made,shown>>
\* Three objects of one bucket: whether the simulator can classify the object
\* and how many occurrences the job's identifier has in it.
Objects == {"two","one","csv"}
Text == [two |-> TRUE, one |-> TRUE, csv |-> FALSE]
Hits == [two |-> 2, one |-> 1, csv |-> 2]
Tokens == {"t1","t2"}
Thresholds == {1,2}
Retention == 2
MaxClock == 3
Eligible(threshold) == {o \in Objects : Text[o] /\ Hits[o] >= threshold}
Live(now) == {f \in findings : now - f.born < Retention}
State == [jobs |-> jobs, findings |-> findings, tokens |-> tokens]
Init == /\ jobs={} /\ findings={} /\ tokens=[t \in Tokens |-> 0] /\ clock=0
        /\ phase="idle" /\ prior=[jobs |-> {}, findings |-> {}, tokens |-> [t \in Tokens |-> 0]]
        /\ permit=FALSE /\ made=0 /\ shown={}

\* CreateClassificationJob: authorization, validation, storage and whether the
\* analyzed objects and identifiers are still current at commit (fresh) decide
\* together whether the job and all of its findings commit, or nothing does.
Create(token,threshold,allowed,valid,durable,fresh) ==
  LET replay == tokens[token] # 0
      ok == allowed /\ valid /\ durable /\ fresh
      id == Cardinality(jobs)+1
      kept == Live(clock)
      new == {[job |-> id, object |-> o, born |-> clock] : o \in Eligible(threshold)}
  IN /\ phase="idle" /\ phase'="created" /\ prior'=State
     /\ permit'=(allowed /\ valid /\ durable /\ fresh /\ ~replay) /\ made'=IF ok /\ ~replay THEN id ELSE 0
     /\ IF allowed /\ replay THEN UNCHANGED <<jobs,findings,tokens>>
        ELSE IF ok THEN /\ jobs'=jobs \cup {[id |-> id, threshold |-> threshold, status |-> "COMPLETE"]}
                        /\ findings'=kept \cup new
                        /\ tokens'=[tokens EXCEPT ![token]=id]
        ELSE UNCHANGED <<jobs,findings,tokens>>
     /\ UNCHANGED <<clock,shown>>

Settle == /\ phase \in {"created","read"} /\ phase'="idle" /\ UNCHANGED <<jobs,findings,tokens,clock,prior,permit,made,shown>>
Tick == /\ phase="idle" /\ clock < MaxClock /\ clock'=clock+1
        /\ UNCHANGED <<jobs,findings,tokens,phase,prior,permit,made,shown>>
\* ListFindings and GetFindings measure retention on the read.
Read == /\ phase="idle" /\ phase'="read" /\ shown'=Live(clock)
        /\ UNCHANGED <<jobs,findings,tokens,clock,prior,permit,made>>
Next == (\E t \in Tokens, h \in Thresholds, a,v,d,f \in BOOLEAN : Create(t,h,a,v,d,f))
        \/ Settle \/ Tick \/ Read \/ UNCHANGED vars

TypeOK == /\ phase \in {"idle","created","read"} /\ clock \in 0..MaxClock /\ permit \in BOOLEAN
          /\ made \in 0..Cardinality(Tokens) /\ \A t \in Tokens : tokens[t] \in 0..Cardinality(Tokens)
JobIds == {j.id : j \in jobs}
\* A finding never exists without the job that produced it.
FindingsHaveJobs == \A f \in findings : f.job \in JobIds
\* A finding reports an object the simulator can classify, holding at least
\* the job's threshold of occurrences.
OnlyDetected == \A f \in findings : \E j \in jobs :
                   j.id=f.job /\ Text[f.object] /\ Hits[f.object] >= j.threshold
\* A refused, invalid, failed or replayed request changes nothing.
RefusedWriteFrame == (phase="created" /\ ~permit) => State=prior
\* A committed job is COMPLETE and has a finding for every eligible object.
CompleteAtCreation == (phase="created" /\ permit) =>
   \E j \in jobs : /\ j.id=made /\ j.status="COMPLETE" /\ j \notin prior.jobs
                   /\ {f.object : f \in {g \in findings : g.job=made}} = Eligible(j.threshold)
\* A client token names one job, and every job was made by one token.
TokenRunsOnce == /\ Cardinality(jobs) = Cardinality({t \in Tokens : tokens[t] # 0})
                 /\ \A t \in Tokens : tokens[t] # 0 => tokens[t] \in JobIds
\* A read never shows a finding that is 90 days old, pruned or not.
RetentionOnRead == phase="read" => \A f \in shown : clock - f.born < Retention
\* A job keeps what is still retained and removes only what expired.
PruneOnlyExpired == (phase="created" /\ permit) =>
   \A f \in prior.findings : (clock - f.born < Retention) <=> (f \in findings)
=============================================================================
