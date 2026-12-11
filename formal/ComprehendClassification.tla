------------------------- MODULE ComprehendClassification -------------------------
EXTENDS Naturals, FiniteSets
VARIABLES steps, clf, granted, model, jobs, outputs, reads, lookups, nextId, last, pClf, pModel, pJobs, pOut, pReads, pLookups
vars == <<steps,clf,granted,model,jobs,outputs,reads,lookups,nextId,last,pClf,pModel,pJobs,pOut,pReads,pLookups>>
Regions == {"east","west"}
Cap == 2
Steps == 5
Kinds == {"none","createDenied","inUse","trained","inError","deleted","denied","refused","completed","failed"}
Init == /\ steps=0 /\ clf=[r \in Regions |-> "none"] /\ granted=[r \in Regions |-> FALSE] /\ model=[r \in Regions |-> FALSE] /\ jobs={}
        /\ outputs=0 /\ reads=0 /\ lookups=0 /\ nextId=0 /\ last="none"
        /\ pClf=clf /\ pModel=model /\ pJobs={} /\ pOut=0 /\ pReads=0 /\ pLookups=0

\* Every action is one request; the bound keeps the counters finite.
Snapshot == /\ steps<Steps /\ steps'=steps+1 /\ pClf'=clf /\ pModel'=model /\ pJobs'=jobs /\ pOut'=outputs /\ pReads'=reads /\ pLookups'=lookups

\* CreateDocumentClassifier: comprehend:CreateDocumentClassifier and iam:PassRole
\* on the data access role are checked before any lookup or S3 read. Training
\* finishes inside the call: TRAINED with a stored model, or IN_ERROR without one.
Create(r, authOk, passOk, dataOk) ==
  /\ Snapshot
  /\ IF ~authOk \/ ~passOk THEN
        /\ last'="createDenied" /\ UNCHANGED <<clf,granted,model,reads,lookups>>
     ELSE IF clf[r] # "none" THEN
        /\ last'="inUse" /\ lookups'=lookups+1 /\ UNCHANGED <<clf,granted,model,reads>>
     ELSE
        /\ lookups'=lookups+1 /\ reads'=reads+1
        /\ clf'=[clf EXCEPT ![r]=IF dataOk THEN "TRAINED" ELSE "IN_ERROR"]
        /\ model'=[model EXCEPT ![r]=dataOk]
        /\ granted'=[granted EXCEPT ![r]=authOk /\ passOk]
        /\ last'=IF dataOk THEN "trained" ELSE "inError"
  /\ UNCHANGED <<jobs,outputs,nextId>>

\* DeleteDocumentClassifier removes the classifier and its model in one transaction.
Delete(r) == /\ clf[r] # "none" /\ Snapshot
             /\ clf'=[clf EXCEPT ![r]="none"] /\ model'=[model EXCEPT ![r]=FALSE]
             /\ last'="deleted" /\ UNCHANGED <<granted,jobs,outputs,reads,lookups,nextId>>

\* StartDocumentClassificationJob in Region r naming the classifier of Region
\* target. The classifier is looked up only after authorization, only in r,
\* and must be TRAINED; the output is written only when the whole run succeeds.
Start(r, target, permitted, dataOk, writeOk) ==
  /\ Snapshot
  /\ IF ~permitted THEN
        /\ last'="denied" /\ UNCHANGED <<jobs,outputs,reads,lookups,nextId>>
     ELSE IF ~(target = r /\ clf[r]="TRAINED") \/ Cardinality(jobs)>=Cap THEN
        /\ last'="refused" /\ lookups'=lookups+1 /\ UNCHANGED <<jobs,outputs,reads,nextId>>
     ELSE
        /\ lookups'=lookups+1 /\ reads'=reads+1 /\ nextId'=nextId+1
        /\ LET ok == dataOk /\ writeOk
               job == [id|->nextId, permitted|->permitted, region|->r, used|->target, trained|->clf[target]="TRAINED",
                       state|->IF ok THEN "COMPLETED" ELSE "FAILED"]
           IN /\ jobs'=jobs \cup {job}
              /\ outputs'=IF ok THEN outputs+1 ELSE outputs
              /\ last'=IF ok THEN "completed" ELSE "failed"
  /\ UNCHANGED <<clf,granted,model>>

Next == \/ \E r \in Regions, a,p,d \in BOOLEAN : Create(r,a,p,d)
        \/ \E r \in Regions : Delete(r)
        \/ \E r,t \in Regions, p,d,w \in BOOLEAN : Start(r,t,p,d,w)
        \/ UNCHANGED vars

TypeOK == /\ last \in Kinds /\ nextId \in 0..Steps /\ steps \in 0..Steps
          /\ \A r \in Regions : clf[r] \in {"none","TRAINED","IN_ERROR"} /\ model[r] \in BOOLEAN
          /\ \A j \in jobs : j.state \in {"COMPLETED","FAILED"}
TrainedHasModel == \A r \in Regions : (clf[r]="TRAINED") = model[r]
CreateNeedsPassRole == /\ last="createDenied" => (clf=pClf /\ model=pModel /\ reads=pReads /\ lookups=pLookups)
                       /\ \A r \in Regions : clf[r] # "none" => granted[r]
InUseChangesNothing == last="inUse" => (clf=pClf /\ model=pModel /\ reads=pReads)
DeniedStartFrame == last="denied" => (jobs=pJobs /\ outputs=pOut /\ reads=pReads /\ lookups=pLookups)
RefusedStartFrame == last="refused" => (jobs=pJobs /\ outputs=pOut /\ reads=pReads)
CompletedWritesOneObject == last="completed" => (outputs=pOut+1 /\ Cardinality(jobs)=Cardinality(pJobs)+1)
FailedJobWritesNothing == last="failed" => (outputs=pOut /\ Cardinality(jobs)=Cardinality(pJobs)+1)
JobsUseTrainedOwnRegion == \A j \in jobs : j.used=j.region /\ j.trained
JobsAuthorized == \A j \in jobs : j.permitted
JobCap == Cardinality(jobs)<=Cap
===================================================================================
