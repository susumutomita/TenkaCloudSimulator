------------------------- MODULE HealthImagingImports -------------------------
\* One AWS HealthImaging data store, its DICOM import jobs and image set
\* versions. A data store is CREATING, then ACTIVE; an import job starts only
\* on an ACTIVE data store and either completes, creating a primary or
\* non-primary image set or adding a version to a primary one and writing its
\* result files, or fails and leaves image sets and results as they were. A
\* client token names at most one job. UpdateImageSetMetadata needs the latest
\* version ID, changing a protected attribute of a non-primary image set needs
\* force, and a revert copies the named version. DeleteDatastore needs a data
\* store without image sets; the image set limit is enforced.
EXTENDS Naturals, Sequences, FiniteSets
Ids == 1..2
MaxSets == 1
MaxVersions == 3
Tokens == {"t1","t2"}
Jobs == 1..2
\* A version: how it was made, the job of an import, the version it was based
\* on, the reverted version, a content value and whether force was set.
Kinds == {"imp","upd","prot","rev"}
Entry == [kind: Kinds, job: 0..2, base: 0..MaxVersions, target: 0..MaxVersions, content: 0..3, forced: BOOLEAN]
VARIABLES ds, live, primary, history, jobs, token, wrote
vars == <<ds,live,primary,history,jobs,token,wrote>>

Completed == {j \in Jobs : jobs[j]="COMPLETED"}

Init == /\ ds="CREATING" /\ live={} /\ primary=[s \in Ids |-> FALSE]
        /\ history=[s \in Ids |-> <<>>] /\ jobs=[j \in Jobs |-> "none"]
        /\ token=[t \in Tokens |-> 0] /\ wrote={}

\* The data store becomes ACTIVE once it has been CREATING for a while.
Activate == /\ ds="CREATING" /\ ds'="ACTIVE"
            /\ UNCHANGED <<live,primary,history,jobs,token,wrote>>

\* StartDICOMImportJob with a new client token. A replay of a known token
\* answers the recorded job and is no step. The job runs to its end inside the
\* request: completion commits image sets and results together, failure
\* (a role, bucket or storage refusal) rolls them back.
Start(t, j) ==
  /\ ds="ACTIVE"
  /\ token[t]=0
  /\ jobs[j]="none" /\ \A k \in Jobs : k < j => jobs[k]#"none"
  /\ token'=[token EXCEPT ![t]=j]
  /\ \/ /\ jobs'=[jobs EXCEPT ![j]="FAILED"]
        /\ UNCHANGED <<live,primary,history,wrote>>
     \/ /\ jobs'=[jobs EXCEPT ![j]="COMPLETED"]
        /\ wrote'=wrote \cup {j}
        /\ \/ \E s \in Ids \ live, p \in BOOLEAN :
                 /\ Cardinality(live) < MaxSets
                 /\ live'=live \cup {s}
                 /\ primary'=[primary EXCEPT ![s]=p]
                 /\ history'=[history EXCEPT ![s] = <<[kind|->"imp",job|->j,base|->0,target|->0,content|->1,forced|->FALSE]>>]
           \/ \E s \in live :
                 /\ primary[s]
                 /\ Len(history[s]) < MaxVersions
                 /\ history'=[history EXCEPT ![s]=Append(@,[kind|->"imp",job|->j,base|->Len(@),target|->0,content|->1,forced|->FALSE])]
                 /\ UNCHANGED <<live,primary>>
  /\ UNCHANGED ds

\* UpdateImageSetMetadata with DICOMUpdates; latest is the latestVersionId the
\* caller sent. A refusal is no step.
Update(s, latest, prot, force) ==
  /\ s \in live
  /\ Len(history[s]) < MaxVersions
  /\ latest = Len(history[s])
  /\ (prot /\ ~primary[s]) => force
  /\ history'=[history EXCEPT ![s]=Append(@,[kind|->IF prot THEN "prot" ELSE "upd",job|->0,base|->latest,target|->0,content|->IF prot THEN 3 ELSE 2,forced|->force])]
  /\ UNCHANGED <<ds,live,primary,jobs,token,wrote>>

\* UpdateImageSetMetadata with revertToVersionId v.
Revert(s, latest, v) ==
  /\ s \in live
  /\ Len(history[s]) < MaxVersions
  /\ latest = Len(history[s])
  /\ v \in 1..Len(history[s])
  /\ history'=[history EXCEPT ![s]=Append(@,[kind|->"rev",job|->0,base|->latest,target|->v,content|->history[s][v].content,forced|->FALSE])]
  /\ UNCHANGED <<ds,live,primary,jobs,token,wrote>>

DeleteImageSet(s) ==
  /\ s \in live
  /\ live'=live \ {s}
  /\ history'=[history EXCEPT ![s] = <<>>]
  /\ primary'=[primary EXCEPT ![s]=FALSE]
  /\ UNCHANGED <<ds,jobs,token,wrote>>

\* DeleteDatastore answers ConflictException while image sets remain.
DeleteDatastore ==
  /\ ds \in {"CREATING","ACTIVE"}
  /\ live = {}
  /\ ds'="DELETED"
  /\ UNCHANGED <<live,primary,history,jobs,token,wrote>>

Next == \/ Activate
        \/ \E t \in Tokens, j \in Jobs : Start(t, j)
        \/ \E s \in Ids, latest \in 0..MaxVersions, prot, force \in BOOLEAN : Update(s, latest, prot, force)
        \/ \E s \in Ids, latest \in 0..MaxVersions, v \in 1..MaxVersions : Revert(s, latest, v)
        \/ \E s \in Ids : DeleteImageSet(s)
        \/ DeleteDatastore

Spec == Init /\ [][Next]_vars

TypeOK == /\ ds \in {"CREATING","ACTIVE","DELETED"}
          /\ live \subseteq Ids
          /\ primary \in [Ids -> BOOLEAN]
          /\ \A s \in Ids : Len(history[s]) <= MaxVersions /\ \A i \in 1..Len(history[s]) : history[s][i] \in Entry
          /\ jobs \in [Jobs -> {"none","COMPLETED","FAILED"}]
          /\ token \in [Tokens -> 0..2]
          /\ wrote \subseteq Jobs

\* Image sets exist only in an ACTIVE data store; a deleted one has none.
ImageSetsNeedActive == live # {} => ds="ACTIVE"
DeletedDatastoreEmpty == ds="DELETED" => live={}
ImageSetLimit == Cardinality(live) <= MaxSets
\* Only a live image set has versions, and it always has at least one.
LiveHasVersions == \A s \in Ids : (s \in live) <=> Len(history[s]) > 0
\* A failed job leaves neither image set versions nor result files.
FailedImportLeavesNothing == \A s \in Ids : \A i \in 1..Len(history[s]) :
  history[s][i].kind="imp" => history[s][i].job \in Completed
ResultsOnlyFromCompleted == wrote = Completed
\* A client token names one job, and every started job has its token.
TokenOneJob == /\ \A t, u \in Tokens : token[t]#0 /\ token[t]=token[u] => t=u
               /\ \A j \in Jobs : jobs[j]#"none" => \E t \in Tokens : token[t]=j
\* Every version is based on the one before it: no update from a stale version.
OptimisticVersions == \A s \in Ids : \A i \in 1..Len(history[s]) : history[s][i].base = i-1
\* A protected attribute of a non-primary image set changes only with force.
ProtectedNeedsForce == \A s \in Ids : ~primary[s] =>
  \A i \in 1..Len(history[s]) : history[s][i].kind="prot" => history[s][i].forced
\* Only primary image sets receive later imports.
NonPrimaryImportedOnce == \A s \in live : ~primary[s] =>
  Cardinality({i \in 1..Len(history[s]) : history[s][i].kind="imp"}) = 1
RevertCopiesTarget == \A s \in Ids : \A i \in 1..Len(history[s]) :
  history[s][i].kind="rev" => /\ history[s][i].target < i
                               /\ history[s][i].content = history[s][history[s][i].target].content
=============================================================================
