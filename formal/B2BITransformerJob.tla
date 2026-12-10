----------------------------- MODULE B2BITransformerJob -----------------------------
EXTENDS Naturals
VARIABLES phase, now, input, job, store, accepted, permit, reqRegion, reqTr, shown
vars == <<phase,now,input,job,store,accepted,permit,reqRegion,reqTr,shown>>
Inputs == {"po1","po2"}
NoJob == [st |-> "none", out |-> "none", reg |-> "none", tr |-> "none", at |-> 0]
Init == /\ phase="init" /\ now=0 /\ input \in Inputs /\ job=NoJob /\ store="none"
        /\ accepted=FALSE /\ permit=FALSE /\ reqRegion="none" /\ reqTr="none" /\ shown="none"

Tick == /\ now<2 /\ phase \in {"init","started"} /\ now'=now+1
        /\ UNCHANGED <<phase,input,job,store,accepted,permit,reqRegion,reqTr,shown>>

\* One StartTransformerJob. A refused call (denied, ineligible transformer, missing
\* input, a missing output bucket whatever the file holds, or an output write that the S3 store cannot take) changes nothing.
Start(allowed,eligible,exists,bucketOk,valid,storeOk,r,t) ==
  LET refused == ~allowed \/ ~eligible \/ ~exists \/ ~bucketOk \/ (valid /\ ~storeOk)
  IN /\ phase="init" /\ phase'="started"
     /\ accepted'=~refused /\ permit'=(allowed /\ eligible /\ exists /\ bucketOk)
     /\ job'=IF refused THEN job
             ELSE IF valid THEN [st |-> "succeeded", out |-> input, reg |-> r, tr |-> t, at |-> now]
             ELSE [st |-> "failed", out |-> "none", reg |-> r, tr |-> t, at |-> now]
     /\ store'=IF refused THEN store ELSE IF valid THEN input ELSE store
     /\ UNCHANGED <<now,input,reqRegion,reqTr,shown>>

\* GetTransformerJob names a Region and a transformer; a job is visible for one period.
Read(r,t) ==
  LET visible == job # NoJob /\ job.reg=r /\ job.tr=t /\ now < job.at+1
  IN /\ phase="started" /\ phase'="read" /\ reqRegion'=r /\ reqTr'=t
     /\ shown'=IF visible THEN job.st ELSE "notfound"
     /\ UNCHANGED <<now,input,job,store,accepted,permit>>

Next == Tick
        \/ (\E a,e,x,b,v,s \in BOOLEAN, r \in {"east","west"}, t \in {"t1","t2"} : Start(a,e,x,b,v,s,r,t))
        \/ (\E r \in {"east","west"}, t \in {"t1","t2"} : Read(r,t))
        \/ UNCHANGED vars

TypeOK == /\ phase \in {"init","started","read"} /\ now \in 0..2 /\ input \in Inputs
          /\ store \in {"none","po1","po2"} /\ accepted \in BOOLEAN
          /\ shown \in {"none","succeeded","failed","notfound"}
AcceptedOnlyIfPermitted == accepted => permit
RefusedStartFrame == (phase \in {"started","read"} /\ ~accepted) => (job=NoJob /\ store="none")
FailedJobNoOutput == (job.st="failed") => (store="none" /\ job.out="none")
OutputFromInput == (job.st="succeeded") => (store=input /\ job.out=input)
ReadScope == (phase="read" /\ shown # "notfound") => (job.reg=reqRegion /\ job.tr=reqTr)
Retention == (phase="read" /\ now >= job.at+1) => shown="notfound"
=============================================================================
