----------------------- MODULE ArtifactDocumentCatalog -----------------------
EXTENDS Naturals
\* Three records of one operator file, pages of one or two records, a restart
\* with the same or another file, and one metadata read answered for a held
\* report and, under the same policy decisions, for a report that is not held.
VARIABLES file, tokFile, tokAfter, count, complete, stale, ver, dHeld, dReq, heldAns, missAns
vars == <<file,tokFile,tokAfter,count,complete,stale,ver,dHeld,dReq,heldAns,missAns>>
N == 3
Positions == 1..N
Limits == 1..2
Files == {"a","b"}
Min(x,y) == IF x < y THEN x ELSE y
Bump(n) == Min(n+1,2)
Init == /\ file="a" /\ tokFile="none" /\ tokAfter=0 /\ count=[p \in Positions |-> 0]
        /\ complete=FALSE /\ stale=FALSE /\ ver="none" /\ dHeld="none" /\ dReq="none"
        /\ heldAns="none" /\ missAns="none"

\* Serve records start+1..end and issue a token only while records remain.
Serve(start,limit,base) ==
  LET end == Min(start+limit,N)
      more == end < N
  IN /\ count'=[p \in Positions |-> IF p > start /\ p <= end THEN Bump(base[p]) ELSE base[p]]
     /\ complete'=~more
     /\ tokFile'=IF more THEN file ELSE "none"
     /\ tokAfter'=IF more THEN end ELSE 0

First(limit) == /\ Serve(0,limit,[p \in Positions |-> 0])
                /\ UNCHANGED <<file,stale,ver,dHeld,dReq,heldAns,missAns>>

\* A token continues only for the file it was issued for.
Continue(limit) ==
  LET start == tokAfter
  IN /\ tokFile # "none" /\ tokFile = file /\ tokAfter >= 1 /\ tokAfter < N
     /\ stale'=(stale \/ tokFile # file)
     /\ Serve(start,limit,count)
     /\ UNCHANGED <<file,ver,dHeld,dReq,heldAns,missAns>>

Restart(f) == /\ file'=f
              /\ UNCHANGED <<tokFile,tokAfter,count,complete,stale,ver,dHeld,dReq,heldAns,missAns>>

\* One report held at one version. v is the requested version: none, the held
\* one or another. dh is the policy decision on the ARN of the held version;
\* dr is the decision on the ARN the request alone determines, which carries
\* the requested version or "*" when none was requested. Naming the held
\* version makes both the same ARN.
Read(v,dh,dr) ==
  /\ (v="held" => dr=dh)
  /\ ver'=v /\ dHeld'=dh /\ dReq'=dr
  /\ heldAns'=IF v="none"
              THEN (IF dh="allow" THEN "detail" ELSE IF dr="allow" THEN "notfound" ELSE "denied")
              ELSE (IF dr # "allow" THEN "denied" ELSE IF v \in {"held"} THEN "detail" ELSE "notfound")
  /\ missAns'=IF dr="allow" THEN "notfound" ELSE "denied"
  /\ UNCHANGED <<file,tokFile,tokAfter,count,complete,stale>>

Next == (\E l \in Limits : First(l) \/ Continue(l)) \/ (\E f \in Files : Restart(f))
        \/ (\E v \in {"none","held","other"}, dh,dr \in {"allow","deny","implicit"} : Read(v,dh,dr))
        \/ UNCHANGED vars

TypeOK == /\ file \in Files /\ tokFile \in Files \cup {"none"} /\ tokAfter \in 0..N
          /\ count \in [Positions -> 0..2] /\ complete \in BOOLEAN /\ stale \in BOOLEAN
          /\ heldAns \in {"none","denied","detail","notfound"} /\ missAns \in {"none","denied","notfound"}
NoRepeat == \A p \in Positions : count[p] <= 1
NoSkip == complete => \A p \in Positions : count[p] = 1
TokenBound == ~stale
DeniedLearnsNothing == heldAns # "detail" => heldAns=missAns
DetailNeedsAllow == heldAns="detail" => dHeld="allow"
HeldVersionOnly == heldAns="detail" => ver \in {"none","held"}
=============================================================================
