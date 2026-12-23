------------------------------ MODULE OmicsReferenceImport ------------------------------
EXTENDS Naturals, Sequences, FiniteSets
\* HealthOmics reference stores of one Region: at most one store, import jobs
\* that finish inside their request and turn each good FASTA source into a
\* reference with its stored bytes, a per-store reference quota, and deletion
\* that keeps references, bytes and jobs consistent. One request at a time.
S == {"s1","s2"}
R == {"r1","r2","r3"}
J == {"j1","j2"}
MaxRefs == 2
Batches == {<<"good">>, <<"bad">>, <<"good","good">>, <<"good","bad">>, <<"bad","good">>, <<"good","good","good">>}
VARIABLES store, ref, content, refFile, job, jobDone, jobTotal, jobStatus
vars == <<store, ref, content, refFile, job, jobDone, jobTotal, jobStatus>>

Init == /\ store = [s \in S |-> "none"] /\ ref = [r \in R |-> "none"] /\ content = [r \in R |-> FALSE]
        /\ refFile = [r \in R |-> "none"] /\ job = [j \in J |-> "none"] /\ jobDone = [j \in J |-> 0] /\ jobTotal = [j \in J |-> 0]
        /\ jobStatus = [j \in J |-> "none"]

Live == {s \in S : store[s] = "live"}
RefsOf(s, f) == {r \in R : f[r] = s}

CreateStore(s) == /\ store[s] = "none" /\ Cardinality(Live) < 1
                  /\ store' = [store EXCEPT ![s] = "live"]
                  /\ UNCHANGED <<ref, content, refFile, job, jobDone, jobTotal, jobStatus>>

\* One source: a good file under the quota takes the lowest free reference.
Step(st, s, file) ==
  LET free == {r \in R : st.ref[r] = "none"}
      pick == CHOOSE r \in free : TRUE
  IN IF file = "good" /\ Cardinality(RefsOf(s, st.ref)) < MaxRefs /\ free # {}
     THEN [ref |-> [st.ref EXCEPT ![pick] = s], content |-> [st.content EXCEPT ![pick] = TRUE],
           refFile |-> [st.refFile EXCEPT ![pick] = file], done |-> st.done + 1]
     ELSE st

RECURSIVE Run(_, _, _)
Run(st, s, files) == IF files = <<>> THEN st ELSE Run(Step(st, s, Head(files)), s, Tail(files))

Import(s, j, files) ==
  LET out == Run([ref |-> ref, content |-> content, refFile |-> refFile, done |-> 0], s, files)
  IN /\ store[s] = "live" /\ job[j] = "none"
     /\ Cardinality(RefsOf(s, ref)) < MaxRefs
     /\ ref' = out.ref /\ content' = out.content /\ refFile' = out.refFile
     /\ job' = [job EXCEPT ![j] = s] /\ jobDone' = [jobDone EXCEPT ![j] = out.done]
     /\ jobTotal' = [jobTotal EXCEPT ![j] = Len(files)]
     /\ jobStatus' = [jobStatus EXCEPT ![j] = IF out.done = Len(files) THEN "COMPLETED"
                                              ELSE IF out.done = 0 THEN "FAILED" ELSE "COMPLETED_WITH_FAILURES"]
     /\ UNCHANGED store

DeleteRef(r) == /\ ref[r] # "none"
                /\ ref' = [ref EXCEPT ![r] = "none"] /\ content' = [content EXCEPT ![r] = FALSE]
                /\ refFile' = [refFile EXCEPT ![r] = "none"]
                /\ UNCHANGED <<store, job, jobDone, jobTotal, jobStatus>>

DeleteStore(s) == /\ store[s] = "live" /\ RefsOf(s, ref) = {}
                  /\ store' = [store EXCEPT ![s] = "none"]
                  /\ job' = [j \in J |-> IF job[j] = s THEN "none" ELSE job[j]]
                  /\ jobDone' = [j \in J |-> IF job[j] = s THEN 0 ELSE jobDone[j]]
                  /\ jobTotal' = [j \in J |-> IF job[j] = s THEN 0 ELSE jobTotal[j]]
                  /\ jobStatus' = [j \in J |-> IF job[j] = s THEN "none" ELSE jobStatus[j]]
                  /\ UNCHANGED <<ref, content, refFile>>

Next == \/ \E s \in S : CreateStore(s) \/ DeleteStore(s) \/ (\E j \in J, b \in Batches : Import(s, j, b))
        \/ \E r \in R : DeleteRef(r)
        \/ UNCHANGED vars

\* The status a job reports from how many of its sources became references.
Status(j) == IF jobDone[j] = jobTotal[j] THEN "COMPLETED" ELSE IF jobDone[j] = 0 THEN "FAILED" ELSE "COMPLETED_WITH_FAILURES"

TypeOK == /\ store \in [S -> {"none","live"}] /\ ref \in [R -> S \cup {"none"}] /\ content \in [R -> BOOLEAN]
          /\ refFile \in [R -> {"none","good","bad"}] /\ job \in [J -> S \cup {"none"}]
          /\ jobDone \in [J -> 0..3] /\ jobTotal \in [J -> 0..3]
          /\ jobStatus \in [J -> {"none","COMPLETED","FAILED","COMPLETED_WITH_FAILURES"}]
StoreQuota == Cardinality(Live) <= 1
ReferenceQuota == \A s \in S : Cardinality(RefsOf(s, ref)) <= MaxRefs
ReferencesInLiveStore == \A r \in R : ref[r] # "none" => store[ref[r]] = "live"
BytesMatchReferences == \A r \in R : content[r] <=> ref[r] # "none"
OnlyGoodFilesStored == \A r \in R : ref[r] # "none" => refFile[r] = "good"
JobsInLiveStore == \A j \in J : job[j] # "none" => store[job[j]] = "live"
JobStatusTruth == \A j \in J : job[j] # "none" => jobStatus[j] = Status(j)
==========================================================================================
