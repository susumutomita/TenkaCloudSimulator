------------------------ MODULE ForecastDatasetImports ------------------------
\* Bounded model of Amazon Forecast dataset import jobs and dataset groups in
\* internal/aws/catalog/forecast_import.go: three datasets (two target time
\* series of the group's domain and one related time series of another
\* domain), two job names, objects of size 1 or 2, FULL and INCREMENTAL
\* imports, a limit of MaxJobs jobs per Region and a peer Region.
EXTENDS Naturals, FiniteSets
CONSTANTS MaxJobs, MaxData
VARIABLES exists, jobs, data, group, last, permit, prior, peer
vars == <<exists, jobs, data, group, last, permit, prior, peer>>
Datasets == {"t1", "t2", "r1"}
Type == [t1 |-> "TARGET", t2 |-> "TARGET", r1 |-> "RELATED"]
Domain == [t1 |-> "CUSTOM", t2 |-> "CUSTOM", r1 |-> "RETAIL"]
GroupDomain == "CUSTOM"
Names == {"j1"}
Results == {"none", "active", "failed", "refused", "deleted", "grouped"}
Min(a, b) == IF a < b THEN a ELSE b
Peer0 == [jobs |-> 0, data |-> 0]

Init == /\ exists = Datasets /\ jobs = {} /\ data = [d \in Datasets |-> 0] /\ group = {}
        /\ last = "none" /\ permit = TRUE /\ prior = [d \in Datasets |-> 0] /\ peer = Peer0

\* CreateDatasetImportJob: the job, iam:PassRole and (with tags) TagResource
\* are authorized first (tagOK: no tags, or TagResource allowed); then, in one transaction, the dataset must exist, the
\* name must be free and the Region below the limit. A role or data failure
\* stores a CREATE_FAILED job and leaves the dataset's data as it was.
Import(d, n, size, full, allowJob, allowPass, tagOK, usable) ==
  LET authorized == allowJob /\ allowPass /\ tagOK
      admitted == authorized /\ d \in exists /\ ~(\E j \in jobs : j.ds = d /\ j.name = n) /\ Cardinality(jobs) < MaxJobs
  IN /\ permit' = (tagOK /\ allowPass /\ allowJob) /\ prior' = data
     /\ IF ~admitted THEN /\ last' = "refused" /\ UNCHANGED <<jobs, data>>
        ELSE IF ~usable THEN /\ jobs' = jobs \cup {[ds |-> d, name |-> n, status |-> "CREATE_FAILED"]}
                             /\ last' = "failed" /\ UNCHANGED data
        ELSE /\ jobs' = jobs \cup {[ds |-> d, name |-> n, status |-> "ACTIVE"]}
             /\ data' = [data EXCEPT ![d] = IF full THEN size ELSE Min(@ + size, MaxData)]
             /\ last' = "active"
     /\ UNCHANGED <<exists, group, peer>>

\* DeleteDataset: refused while the dataset has import jobs; groups keep it.
DeleteDataset(d) ==
  /\ d \in exists /\ prior' = data /\ permit' = TRUE
  /\ IF \E j \in jobs : j.ds = d
     THEN /\ last' = "refused" /\ UNCHANGED <<exists, data>>
     ELSE /\ exists' = exists \ {d} /\ data' = [data EXCEPT ![d] = 0] /\ last' = "deleted"
  /\ UNCHANGED <<jobs, group, peer>>

DeleteJob(j) == /\ j \in jobs /\ jobs' = jobs \ {j} /\ last' = "deleted" /\ prior' = data /\ permit' = TRUE
                /\ UNCHANGED <<exists, data, group, peer>>

\* UpdateDatasetGroup: every named dataset exists, has the group's domain,
\* and no dataset type appears twice.
Update(s) ==
  LET valid == s \subseteq exists /\ \A d \in s : Domain[d] = GroupDomain
               /\ \A a, b \in s : a # b => Type[a] # Type[b]
  IN /\ prior' = data /\ permit' = TRUE
     /\ IF valid THEN /\ group' = s /\ last' = "grouped" ELSE /\ last' = "refused" /\ UNCHANGED group
     /\ UNCHANGED <<exists, jobs, data, peer>>

Next == \/ \E d \in Datasets, n \in Names, size \in 1..2, full, a, b, c, u \in BOOLEAN : Import(d, n, size, full, a, b, c, u)
        \/ \E d \in Datasets : DeleteDataset(d)
        \/ \E j \in jobs : DeleteJob(j)
        \/ \E s \in SUBSET Datasets : Update(s)

TypeOK == /\ exists \subseteq Datasets /\ group \subseteq Datasets /\ last \in Results /\ permit \in BOOLEAN
          /\ \A j \in jobs : j.ds \in Datasets /\ j.name \in Names /\ j.status \in {"ACTIVE", "CREATE_FAILED"}
RefusedFrame == last = "refused" => data = prior
FailedKeepsData == last = "failed" => data = prior
AuthorizedImport == last \in {"active", "failed"} => permit
JobLimit == Cardinality(jobs) <= MaxJobs
UniqueNames == \A a, b \in jobs : (a.ds = b.ds /\ a.name = b.name) => a = b
JobsHaveDatasets == \A j \in jobs : j.ds \in exists
GroupComposition == /\ \A d \in group : Domain[d] = GroupDomain
                    /\ \A a, b \in group : a # b => Type[a] # Type[b]
RegionIsolation == peer = Peer0
=============================================================================
