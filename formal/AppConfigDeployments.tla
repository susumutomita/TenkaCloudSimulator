---------------------------- MODULE AppConfigDeployments ----------------------------
EXTENDS Naturals, FiniteSets
VARIABLES now, nextDep, dep, versions, nextVer, issuedV, res, last, snap
vars == <<now,nextDep,dep,versions,nextVer,issuedV,res,last,snap>>
Core == <<dep,versions,nextDep,nextVer,issuedV,res>>

MaxT == 4
Dur == 2
Bake == 1
Window == 0
MaxDep == 2
MaxVer == 2
Deps == 1..MaxDep
AllRes == {"environment","profile","strategy"}
Blank == [used |-> FALSE, ver |-> 0, start |-> 0, stop |-> "none", stopAt |-> 0,
          from |-> "none", allow |-> FALSE, latest |-> FALSE, age |-> 0,
          frozen |-> 0, obs |-> 0]

Init == /\ now=0 /\ nextDep=1 /\ dep=[n \in Deps |-> Blank] /\ versions={}
        /\ nextVer=1 /\ issuedV={} /\ res=AllRes /\ last="none" /\ snap="none"

PctAt(n,t) == IF t >= dep[n].start+Dur THEN 2 ELSE ((t-dep[n].start)*2) \div Dur
St(n) == LET d == dep[n] IN
  IF d.stop="rolledBack" THEN "ROLLED_BACK"
  ELSE IF d.stop="reverted" THEN "REVERTED"
  ELSE IF now >= d.start+Dur+Bake THEN "COMPLETE"
  ELSE IF now >= d.start+Dur THEN "BAKING" ELSE "DEPLOYING"
Pct(n) == CASE dep[n].stop="rolledBack" -> PctAt(n, dep[n].stopAt)
            [] dep[n].stop="reverted" -> 2
            [] OTHER -> PctAt(n, now)
InProg(n) == dep[n].used /\ St(n) \in {"DEPLOYING","BAKING"}
Busy == \E n \in Deps : InProg(n)

Refuse == /\ last'="refused" /\ snap'=Core
          /\ UNCHANGED <<now,nextDep,dep,versions,nextVer,issuedV,res>>

Tick == /\ now<MaxT /\ now'=now+1 /\ last'="none" /\ snap'="none"
        /\ UNCHANGED <<nextDep,dep,versions,nextVer,issuedV,res>>

CreateVersion == /\ nextVer<=MaxVer /\ versions'=versions \cup {nextVer}
                 /\ nextVer'=nextVer+1 /\ issuedV'=issuedV \cup {nextVer}
                 /\ last'="none" /\ snap'="none" /\ UNCHANGED <<now,nextDep,dep,res>>

DeleteVersion(v) ==
  /\ v \in versions
  /\ IF \E n \in Deps : InProg(n) /\ dep[n].ver=v
     THEN Refuse
     ELSE /\ versions'=versions \ {v} /\ last'="none" /\ snap'="none"
          /\ nextVer'=nextVer /\ UNCHANGED <<now,nextDep,dep,issuedV,res>>

DeleteResource(r) ==
  /\ r \in res
  /\ IF Busy THEN Refuse
     ELSE /\ res'=res \ {r} /\ last'="none" /\ snap'="none"
          /\ UNCHANGED <<now,nextDep,dep,versions,nextVer,issuedV>>

StartDeployment(v) ==
  /\ nextDep<=MaxDep
  /\ IF v \in versions /\ ~Busy /\ res=AllRes
     THEN /\ dep'=[dep EXCEPT ![nextDep]=[Blank EXCEPT !.used=TRUE,!.ver=v,!.start=now]]
          /\ nextDep'=nextDep+1 /\ last'="none" /\ snap'="none"
          /\ UNCHANGED <<now,versions,nextVer,issuedV,res>>
     ELSE /\ last'="refused" /\ snap'=Core /\ nextDep'=nextDep
          /\ UNCHANGED <<now,dep,versions,nextVer,issuedV,res>>

StopDeployment(n,allow) ==
  /\ dep[n].used
  /\ LET d == dep[n]
         s == St(n)
         done == d.start+Dur+Bake
         kind == IF d.stop # "none" THEN "none"
                 ELSE IF s="DEPLOYING" THEN "rolledBack"
                 ELSE IF ~allow THEN "none"
                 ELSE IF s="BAKING" THEN "rolledBack"
                 ELSE IF now-done<=Window /\ n=nextDep-1 THEN "reverted" ELSE "none"
     IN IF kind="none" THEN Refuse
        ELSE /\ dep'=[dep EXCEPT ![n]=[d EXCEPT !.stop=kind,!.stopAt=now,!.from=s,
                         !.allow=allow,!.latest=(n=nextDep-1),
                         !.age=IF s="COMPLETE" THEN now-done ELSE 0,
                         !.frozen=IF kind="reverted" THEN 2 ELSE PctAt(n,now)]]
             /\ last'="none" /\ snap'="none"
             /\ UNCHANGED <<now,nextDep,versions,nextVer,issuedV,res>>

Observe(n) == /\ dep[n].used /\ dep'=[dep EXCEPT ![n].obs=Pct(n)]
              /\ last'="none" /\ snap'="none"
              /\ UNCHANGED <<now,nextDep,versions,nextVer,issuedV,res>>

Next == Tick \/ CreateVersion \/ (\E v \in 1..(MaxVer+1) : DeleteVersion(v))
        \/ (\E r \in AllRes : DeleteResource(r))
        \/ (\E v \in 1..(MaxVer+1) : StartDeployment(v))
        \/ (\E n \in Deps, a \in BOOLEAN : StopDeployment(n,a))
        \/ (\E n \in Deps : Observe(n)) \/ UNCHANGED vars

TypeOK == /\ now \in 0..MaxT /\ nextDep \in 1..(MaxDep+1) /\ nextVer \in 1..(MaxVer+1)
          /\ versions \subseteq 1..MaxVer /\ issuedV \subseteq 1..MaxVer /\ res \subseteq AllRes
          /\ last \in {"none","refused"}
OneInProgress == Cardinality({n \in Deps : InProg(n)}) <= 1
RefusedFrame == last="refused" => snap=Core
NumbersStrict == \A n \in Deps : dep[n].used <=> n < nextDep
NoReuse == /\ nextVer \notin issuedV /\ versions \subseteq issuedV
           /\ nextVer = Cardinality(issuedV)+1
StopRules == \A n \in Deps : dep[n].stop="rolledBack" =>
               (dep[n].from="DEPLOYING" \/ (dep[n].allow /\ dep[n].from="BAKING"))
RevertRules == \A n \in Deps : dep[n].stop="reverted" =>
               (dep[n].allow /\ dep[n].from="COMPLETE" /\ dep[n].latest /\ dep[n].age<=Window)
PctMonotonic == \A n \in Deps : dep[n].used => Pct(n) >= dep[n].obs
StoppedFrozen == \A n \in Deps : dep[n].stop # "none" => Pct(n)=dep[n].frozen
StoppedTerminal == \A n \in Deps : dep[n].stop # "none" =>
                     St(n)=IF dep[n].stop="rolledBack" THEN "ROLLED_BACK" ELSE "REVERTED"
InUseIntact == \A n \in Deps : InProg(n) => (dep[n].ver \in versions /\ res=AllRes)
=============================================================================
