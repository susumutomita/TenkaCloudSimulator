----------------------- MODULE ManagedFlinkApplications -----------------------
EXTENDS Naturals

VARIABLES ver, hist, prior, priorHist, op, target, given, stamped, permit, phase
vars == <<ver,hist,prior,priorHist,op,target,given,stamped,permit,phase>>
MaxVersion == 3
Regions == {"r1","r2"}
Ops == {"create","update","delete"}
VersionIds == 0..MaxVersion
Upto(n) == {i \in 1..MaxVersion : i <= n}

Init == /\ ver=[r \in Regions |-> 0] /\ hist=[r \in Regions |-> {}]
        /\ prior=ver /\ priorHist=hist /\ op="none" /\ target="r1" /\ given=0 /\ stamped=FALSE
        /\ permit=FALSE /\ phase="ready"

\* One request against one Region: a denied, invalid, stale or duplicate
\* request changes nothing, a successful one changes only its own Region.
Change(k,r,allowed,cur,stamp) ==
  LET want == allowed /\ CASE k="create" -> ver[r]=0
                           [] k="update" -> ver[r]>0 /\ cur=ver[r] /\ ver[r]<MaxVersion
                           [] OTHER -> ver[r]>0 /\ stamp
      ok == want
      nextVer == CASE k="create" -> 1 [] k="update" -> ver[r]+1 [] OTHER -> 0
      nextHist == CASE k="create" -> {1} [] k="update" -> hist[r] \union {ver[r]+1} [] OTHER -> {}
  IN /\ phase="ready" /\ phase'="finished"
     /\ prior'=ver /\ priorHist'=hist /\ op'=k /\ target'=r /\ given'=cur /\ stamped'=stamp /\ permit'=want
     /\ ver'=IF ok THEN [ver EXCEPT ![r]=nextVer] ELSE ver
     /\ hist'=IF ok THEN [hist EXCEPT ![r]=nextHist] ELSE hist

Reopen == /\ phase="finished" /\ phase'="ready" /\ UNCHANGED <<ver,hist,prior,priorHist,op,target,given,stamped,permit>>
Next == (\E k \in Ops, r \in Regions, a,s \in BOOLEAN, c \in VersionIds : Change(k,r,a,c,s))
        \/ Reopen \/ UNCHANGED vars

TypeOK == /\ ver \in [Regions -> VersionIds] /\ hist \in [Regions -> SUBSET (1..MaxVersion)]
          /\ phase \in {"ready","finished"} /\ permit \in BOOLEAN /\ stamped \in BOOLEAN
FailedWriteFrame == (phase="finished" /\ ~permit) => (ver=prior /\ hist=priorHist)
PeerFrame == phase="finished" => \A q \in Regions \ {target} : ver[q]=prior[q] /\ hist[q]=priorHist[q]
StaleNeverCommits == (phase="finished" /\ op="update" /\ given # prior[target]) => ver[target]=prior[target]
CreateStartsAtOne == (phase="finished" /\ permit /\ op="create") =>
                       (prior[target]=0 /\ ver[target]=1 /\ hist[target]={1})
UpdateAdvancesByOne == (phase="finished" /\ permit /\ op="update") =>
                         (ver[target]=prior[target]+1 /\ hist[target]=priorHist[target] \union {ver[target]})
DeleteNeedsMatchingStamp == (phase="finished" /\ op="delete" /\ ~stamped) => ver[target]=prior[target]
DeleteRemovesVersions == (phase="finished" /\ permit /\ op="delete") => (ver[target]=0 /\ hist[target]={})
VersionsContiguous == \A r \in Regions : hist[r]=Upto(ver[r])
=============================================================================
