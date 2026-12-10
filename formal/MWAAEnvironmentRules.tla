------------------------- MODULE MWAAEnvironmentRules -------------------------
EXTENDS Naturals, FiniteSets
VARIABLES env, prior, clock, phase, op, opRegion, opName, permit
vars == <<env,prior,clock,phase,op,opRegion,opName,permit>>
Regions == {"east","tokyo"}
Names == {"a","b"}
Limit == 1
Classes == {"micro","small"}
Families == {"two","three"}
Counts == {1,2}
Kinds == {"create","update","delete"}
Absent == [lo |-> 1, hi |-> 1, cls |-> "small", fam |-> "two", sch |-> 1, status |-> "CREATING", on |-> FALSE]
Config == [lo: Counts, hi: Counts, cls: Classes, fam: Families, sch: Counts, status: {"CREATING","AVAILABLE"}, on: BOOLEAN]
Other(r) == IF r="east" THEN "tokyo" ELSE "east"
Empty == [r \in Regions |-> [n \in Names |-> Absent]]
Live(e,r) == {n \in Names : e[r][n].on}
Valid(lo,hi,cls,sch) == lo <= hi /\ (cls="micro" => sch=1)
Init == /\ env=Empty /\ prior=Empty /\ clock=0 /\ phase="ready"
        /\ op="none" /\ opRegion="east" /\ opName="a" /\ permit=FALSE

Write(k,r,n,lo,hi,cls,fam,sch,allowed,durable) ==
  LET exists == env[r][n].on
      merged == [env[r][n] EXCEPT !.lo=lo, !.hi=hi, !.cls=cls, !.fam=fam]
      okCreate == allowed /\ durable /\ ~exists /\ Cardinality(Live(env,r) \ {n}) < Limit /\ Valid(lo,hi,cls,sch)
      okUpdate == allowed /\ durable /\ exists /\ fam = env[r][n].fam /\ Valid(merged.lo,merged.hi,merged.cls,merged.sch)
      okDelete == allowed /\ durable /\ exists
      permitted == CASE k="create" -> allowed /\ durable /\ ~exists /\ Cardinality(Live(env,r) \ {n}) < Limit /\ Valid(lo,hi,cls,sch)
                     [] k="update" -> allowed /\ durable /\ exists /\ fam = env[r][n].fam /\ Valid(merged.lo,merged.hi,merged.cls,merged.sch)
                     [] OTHER -> allowed /\ durable /\ exists
      ok == CASE k="create" -> okCreate [] k="update" -> okUpdate [] OTHER -> okDelete
      next == CASE k="create" -> [env EXCEPT ![r][n]=[lo|->lo,hi|->hi,cls|->cls,fam|->fam,sch|->sch,status|->"CREATING",on|->TRUE]]
                [] k="update" -> [env EXCEPT ![r][n]=merged]
                [] OTHER -> [env EXCEPT ![r][n]=Absent]
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=env /\ op'=k /\ opRegion'=r /\ opName'=n
     /\ permit'=permitted
     /\ env'=IF ok THEN next ELSE env
     /\ UNCHANGED clock

Tick == /\ phase="ready" /\ clock < 3 /\ clock'=clock+1
        /\ env'=env
        /\ UNCHANGED <<prior,phase,op,opRegion,opName,permit>>
Reopen == /\ phase="finished" /\ phase'="ready" /\ prior'=env
          /\ UNCHANGED <<env,clock,op,opRegion,opName,permit>>
Next == (\E k \in Kinds, r \in Regions, n \in Names, lo,hi,sch \in Counts, c \in Classes, f \in Families, a,d \in BOOLEAN :
            Write(k,r,n,lo,hi,c,f,sch,a,d))
        \/ Tick \/ Reopen \/ UNCHANGED vars

TypeOK == /\ phase \in {"ready","finished"} /\ permit \in BOOLEAN /\ clock \in 0..3
          /\ env \in [Regions -> [Names -> Config]]
CapacityOrdered == \A r \in Regions, n \in Names : env[r][n].on => env[r][n].lo <= env[r][n].hi
ClassSchedulers == \A r \in Regions, n \in Names : env[r][n].on => (env[r][n].cls="micro" => env[r][n].sch=1)
FailedWriteFrame == (phase="finished" /\ ~permit) => env=prior
RegionIsolation == phase="finished" => env[Other(opRegion)] = prior[Other(opRegion)]
RegionLimit == \A r \in Regions : Cardinality(Live(env,r)) <= Limit
StatusStaysCreating == \A r \in Regions, n \in Names : env[r][n].on => env[r][n].status="CREATING"
VersionFamilyStable == (phase="finished" /\ permit /\ op="update") => env[opRegion][opName].fam = prior[opRegion][opName].fam
DeleteRemoves == (phase="finished" /\ permit /\ op="delete") => ~env[opRegion][opName].on /\ prior[opRegion][opName].on
=============================================================================
