------------------------- MODULE MWAAEnvironmentRules -------------------------
EXTENDS Naturals, FiniteSets
VARIABLES env, prior, phase, op, opRegion, opName, permit
vars == <<env,prior,phase,op,opRegion,opName,permit>>
Regions == {"east","tokyo"}
Names == {"a","b"}
Limit == 1
Classes == {"micro","small"}
Families == {"two","three"}
Counts == {1,2}
Kinds == {"create","update","delete"}
\* read is what the worker found when it read the DAG folder: nothing yet, a
\* folder it can use, or a refusal.
Reads == {"none","good","bad"}
\* passed is whether a caller with iam:PassRole gave the environment its role.
Absent == [ord |-> TRUE, cls |-> "small", fam |-> "two", sch |-> 1, status |-> "CREATING", read |-> "none", passed |-> FALSE, on |-> FALSE]
Config == [ord: BOOLEAN, cls: Classes, fam: Families, sch: Counts, status: {"CREATING","AVAILABLE","CREATE_FAILED"}, read: Reads, passed: BOOLEAN, on: BOOLEAN]
Other(r) == IF r="east" THEN "tokyo" ELSE "east"
Empty == [r \in Regions |-> [n \in Names |-> Absent]]
Live(e,r) == {n \in Names : e[r][n].on}
Valid(ord,cls,sch) == ord /\ (cls="micro" => sch=1)
\* An earlier release stored environments without checking iam:PassRole.
Earlier == [Empty EXCEPT !["east"]["a"].on=TRUE]
Init == /\ env \in {Empty,Earlier} /\ prior=env /\ phase="ready"
        /\ op="none" /\ opRegion="east" /\ opName="a" /\ permit=FALSE

Write(k,r,n,ord,cls,fam,sch,role,allowed,durable) ==
  LET exists == env[r][n].on
      merged == [env[r][n] EXCEPT !.ord=ord, !.cls=cls, !.fam=fam, !.passed=@ \/ role]
      okCreate == allowed /\ durable /\ ~exists /\ Cardinality(Live(env,r) \ {n}) < Limit /\ Valid(ord,cls,sch)
      okUpdate == allowed /\ durable /\ exists /\ env[r][n].status # "CREATE_FAILED" /\ fam = env[r][n].fam /\ Valid(merged.ord,merged.cls,merged.sch)
      okDelete == allowed /\ durable /\ exists
      permitted == CASE k="create" -> allowed /\ durable /\ ~exists /\ Cardinality(Live(env,r) \ {n}) < Limit /\ Valid(ord,cls,sch)
                     [] k="update" -> allowed /\ durable /\ exists /\ env[r][n].status # "CREATE_FAILED" /\ fam = env[r][n].fam /\ Valid(merged.ord,merged.cls,merged.sch)
                     [] OTHER -> allowed /\ durable /\ exists
      ok == CASE k="create" -> okCreate [] k="update" -> okUpdate [] OTHER -> okDelete
      next == CASE k="create" -> [env EXCEPT ![r][n]=[ord|->ord,cls|->cls,fam|->fam,sch|->sch,status|->"CREATING",read|->"none",passed|->TRUE,on|->TRUE]]
                [] k="update" -> [env EXCEPT ![r][n]=merged]
                [] OTHER -> [env EXCEPT ![r][n]=Absent]
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=env /\ op'=k /\ opRegion'=r /\ opName'=n
     /\ permit'=permitted
     /\ env'=IF ok THEN next ELSE env

\* The worker reads the folder of an environment that is being created, as its
\* role, so somebody has to have passed the role. Only Airflow 2 can run DAGs here.
Provision(r,n,read) ==
  /\ phase="ready" /\ env[r][n].on /\ env[r][n].status="CREATING" /\ env[r][n].passed
  /\ phase'="finished" /\ prior'=env /\ op'="provision" /\ opRegion'=r /\ opName'=n /\ permit'=TRUE
  /\ env'=[env EXCEPT ![r][n].read=read,
                      ![r][n].status=IF read="good" /\ env[r][n].fam="two" THEN "AVAILABLE" ELSE "CREATE_FAILED"]

Tick == /\ phase="ready"
        /\ env'=env
        /\ UNCHANGED <<prior,phase,op,opRegion,opName,permit>>
\* The rules about a request look at its finished step, so the next one starts
\* without it. That keeps the state space small.
Reopen == /\ phase="finished" /\ phase'="ready" /\ prior'=env
          /\ op'="none" /\ opRegion'="east" /\ opName'="a" /\ permit'=FALSE
          /\ UNCHANGED env
Next == (\E k \in Kinds, r \in Regions, n \in Names, o \in BOOLEAN, c \in Classes, f \in Families, sch \in Counts, role,a,d \in BOOLEAN :
            Write(k,r,n,o,c,f,sch,role,a,d))
        \/ (\E r \in Regions, n \in Names, read \in {"good","bad"} : Provision(r,n,read))
        \/ Tick \/ Reopen \/ UNCHANGED vars

TypeOK == /\ phase \in {"ready","finished"} /\ permit \in BOOLEAN
          /\ env \in [Regions -> [Names -> Config]]
CapacityOrdered == \A r \in Regions, n \in Names : env[r][n].on => env[r][n].ord
ClassSchedulers == \A r \in Regions, n \in Names : env[r][n].on => (env[r][n].cls="micro" => env[r][n].sch=1)
FailedWriteFrame == (phase="finished" /\ ~permit) => env=prior
RegionIsolation == phase="finished" => env[Other(opRegion)] = prior[Other(opRegion)]
RegionLimit == \A r \in Regions : Cardinality(Live(env,r)) <= Limit
\* Until its folder is read, nothing takes an environment out of CREATING.
StatusStaysCreating == \A r \in Regions, n \in Names : env[r][n].on /\ env[r][n].read="none" => env[r][n].status="CREATING"
StatusFollowsFolder == \A r \in Regions, n \in Names : env[r][n].on /\ env[r][n].read#"none" =>
  env[r][n].status = IF env[r][n].read="good" /\ env[r][n].fam="two" THEN "AVAILABLE" ELSE "CREATE_FAILED"
RoleWasPassed == \A r \in Regions, n \in Names : env[r][n].on /\ env[r][n].read#"none" => env[r][n].passed
VersionFamilyStable == (phase="finished" /\ permit /\ op="update") => env[opRegion][opName].fam = prior[opRegion][opName].fam
DeleteRemoves == (phase="finished" /\ permit /\ op="delete") => ~env[opRegion][opName].on /\ prior[opRegion][opName].on
=============================================================================
