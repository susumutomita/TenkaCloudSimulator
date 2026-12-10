----------------------- MODULE ArtifactDocumentCatalog -----------------------
EXTENDS Naturals
\* Three records of one operator file, pages of one or two records, a restart
\* with the same or another file, and one metadata read with its decision.
VARIABLES file, tokFile, tokAfter, count, complete, stale, decision, target, checked, answer
vars == <<file,tokFile,tokAfter,count,complete,stale,decision,target,checked,answer>>
N == 3
Positions == 1..N
Limits == 1..2
Files == {"a","b"}
Min(x,y) == IF x < y THEN x ELSE y
Bump(n) == Min(n+1,2)
Init == /\ file="a" /\ tokFile="none" /\ tokAfter=0 /\ count=[p \in Positions |-> 0]
        /\ complete=FALSE /\ stale=FALSE /\ decision="none" /\ target = <<"none","none">>
        /\ checked="none" /\ answer="none"

\* Serve records start+1..end and issue a token only while records remain.
Serve(start,limit,base) ==
  LET end == Min(start+limit,N)
      more == end < N
  IN /\ count'=[p \in Positions |-> IF p > start /\ p <= end THEN Bump(base[p]) ELSE base[p]]
     /\ complete'=~more
     /\ tokFile'=IF more THEN file ELSE "none"
     /\ tokAfter'=IF more THEN end ELSE 0

First(limit) == /\ Serve(0,limit,[p \in Positions |-> 0])
                /\ UNCHANGED <<file,stale,decision,target,checked,answer>>

\* A token continues only for the file it was issued for.
Continue(limit) ==
  LET start == tokAfter
  IN /\ tokFile # "none" /\ tokFile = file /\ tokAfter >= 1 /\ tokAfter < N
     /\ stale'=(stale \/ tokFile # file)
     /\ Serve(start,limit,count)
     /\ UNCHANGED <<file,decision,target,checked,answer>>

Restart(f) == /\ file'=f
              /\ UNCHANGED <<tokFile,tokAfter,count,complete,stale,decision,target,checked,answer>>

\* One held report at one version. The report ARN is checked before the
\* answer says whether the report exists.
Read(id,version,d) ==
  /\ decision'=d /\ target' = <<id,version>>
  /\ checked'=IF version # "none" THEN version ELSE IF id="held" THEN "held" ELSE "any"
  /\ answer'=IF d # "allow" THEN "denied"
             ELSE IF id="held" /\ version \in {"none","held"} THEN "detail" ELSE "notfound"
  /\ UNCHANGED <<file,tokFile,tokAfter,count,complete,stale>>

Next == (\E l \in Limits : First(l) \/ Continue(l)) \/ (\E f \in Files : Restart(f))
        \/ (\E id \in {"held","unknown"}, v \in {"none","held","other"}, d \in {"allow","deny","implicit"} : Read(id,v,d))
        \/ UNCHANGED vars

TypeOK == /\ file \in Files /\ tokFile \in Files \cup {"none"} /\ tokAfter \in 0..N
          /\ count \in [Positions -> 0..2] /\ complete \in BOOLEAN /\ stale \in BOOLEAN
          /\ answer \in {"none","denied","detail","notfound"}
NoRepeat == \A p \in Positions : count[p] <= 1
NoSkip == complete => \A p \in Positions : count[p] = 1
TokenBound == ~stale
DeniedLearnsNothing == decision \in {"deny","implicit"} => answer="denied"
HeldVersionOnly == answer="detail" => (target[1]="held" /\ target[2] \in {"none","held"})
CheckedResource == /\ (target[2] \in {"held","other"} => checked=target[2])
                   /\ (target = <<"held","none">> => checked="held")
                   /\ (target = <<"unknown","none">> => checked="any")
=============================================================================
