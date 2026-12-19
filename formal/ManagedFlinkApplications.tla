----------------------- MODULE ManagedFlinkApplications -----------------------
EXTENDS Naturals

VARIABLES ver, hist, prior, priorHist, op, target, given, stamped, permit, phase,
          rt, vrt, born, priorRt, priorVrt
vars == <<ver,hist,prior,priorHist,op,target,given,stamped,permit,phase,rt,vrt,born,priorRt,priorVrt>>
MaxVersion == 3
Regions == {"r1","r2"}
Ops == {"create","update","delete"}
VersionIds == 0..MaxVersion
Upto(n) == {i \in 1..MaxVersion : i <= n}
\* Two Apache Flink runtimes and one Studio runtime. A READY Flink application
\* may move to any Flink runtime; a Studio application keeps its runtime.
Runtimes == {"F","G","Z"}
Flink == {"F","G"}
NoRuntime == [v \in 1..MaxVersion |-> "none"]
Upgradable(from,to) == to=from \/ (from \in Flink /\ to \in Flink)

Init == /\ ver=[r \in Regions |-> 0] /\ hist=[r \in Regions |-> {}]
        /\ prior=ver /\ priorHist=hist /\ op="none" /\ target="r1" /\ given=0 /\ stamped=FALSE
        /\ permit=FALSE /\ phase="ready"
        /\ rt=[r \in Regions |-> "none"] /\ vrt=[r \in Regions |-> NoRuntime] /\ born=rt
        /\ priorRt=rt /\ priorVrt=vrt

\* One request against one Region: a denied, invalid, stale or duplicate
\* request changes nothing, a successful one changes only its own Region.
Change(k,r,allowed,cur,stamp,t) ==
  LET want == allowed /\ CASE k="create" -> ver[r]=0
                           [] k="update" -> ver[r]>0 /\ cur=ver[r] /\ ver[r]<MaxVersion /\ Upgradable(rt[r],t)
                           [] OTHER -> ver[r]>0 /\ stamp
      ok == want
      nextVer == CASE k="create" -> 1 [] k="update" -> ver[r]+1 [] OTHER -> 0
      nextHist == CASE k="create" -> {1} [] k="update" -> hist[r] \union {ver[r]+1} [] OTHER -> {}
      nextRt == IF k="delete" THEN "none" ELSE t
      nextVrt == CASE k="create" -> [NoRuntime EXCEPT ![1]=t]
                   [] k="update" -> [vrt[r] EXCEPT ![ver[r]+1]=t]
                   [] OTHER -> NoRuntime
  IN /\ phase="ready" /\ phase'="finished"
     /\ prior'=ver /\ priorHist'=hist /\ op'=k /\ target'=r /\ given'=cur /\ stamped'=stamp /\ permit'=want
     /\ priorRt'=rt /\ priorVrt'=vrt
     /\ rt'=IF ok THEN [rt EXCEPT ![r]=nextRt] ELSE rt
     /\ vrt'=IF ok THEN [vrt EXCEPT ![r]=nextVrt] ELSE vrt
     /\ born'=IF ok /\ k="create" THEN [born EXCEPT ![r]=t] ELSE IF ok /\ k="delete" THEN [born EXCEPT ![r]="none"] ELSE born
     /\ ver'=IF ok THEN [ver EXCEPT ![r]=nextVer] ELSE ver
     /\ hist'=IF ok THEN [hist EXCEPT ![r]=nextHist] ELSE hist

Reopen == /\ phase="finished" /\ phase'="ready" /\ UNCHANGED <<ver,hist,prior,priorHist,op,target,given,stamped,permit,rt,vrt,born,priorRt,priorVrt>>
Next == (\E k \in Ops, r \in Regions, a,s \in BOOLEAN, c \in VersionIds, t \in Runtimes : Change(k,r,a,c,s,t))
        \/ Reopen \/ UNCHANGED vars

TypeOK == /\ ver \in [Regions -> VersionIds] /\ hist \in [Regions -> SUBSET (1..MaxVersion)]
          /\ phase \in {"ready","finished"} /\ permit \in BOOLEAN /\ stamped \in BOOLEAN
FailedWriteFrame == (phase="finished" /\ ~permit) => (ver=prior /\ hist=priorHist /\ rt=priorRt /\ vrt=priorVrt)
PeerFrame == phase="finished" => \A q \in Regions \ {target} : ver[q]=prior[q] /\ hist[q]=priorHist[q] /\ rt[q]=priorRt[q]
StaleNeverCommits == (phase="finished" /\ op="update" /\ given # prior[target]) => ver[target]=prior[target]
CreateStartsAtOne == (phase="finished" /\ permit /\ op="create") =>
                       (prior[target]=0 /\ ver[target]=1 /\ hist[target]={1})
UpdateAdvancesByOne == (phase="finished" /\ permit /\ op="update") =>
                         (ver[target]=prior[target]+1 /\ hist[target]=priorHist[target] \union {ver[target]})
DeleteNeedsMatchingStamp == (phase="finished" /\ op="delete" /\ ~stamped) => ver[target]=prior[target]
DeleteRemovesVersions == (phase="finished" /\ permit /\ op="delete") => (ver[target]=0 /\ hist[target]={})
VersionsContiguous == \A r \in Regions : hist[r]=Upto(ver[r])
\* The runtime family never changes: a Studio application stays Studio and a
\* Flink application stays Flink, whatever upgrades were accepted.
UpgradeKeepsFamily == \A r \in Regions : ver[r]>0 => ((born[r]="Z") = (rt[r]="Z"))
\* The current runtime is the runtime of the current version.
CurrentVersionRuntime == \A r \in Regions : ver[r]>0 => vrt[r][ver[r]]=rt[r]
\* An update never rewrites the runtime of an earlier version.
EarlierVersionsKeepRuntime == (phase="finished" /\ op="update") =>
                                \A v \in priorHist[target] : vrt[target][v]=priorVrt[target][v]
=============================================================================
