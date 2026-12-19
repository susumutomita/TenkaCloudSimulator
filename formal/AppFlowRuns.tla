------------------------------ MODULE AppFlowRuns ------------------------------
EXTENDS Naturals, Sequences, FiniteSets
VARIABLES live, runnable, records, tokens, written, recorded, runRegion, next, outcome, lastKey, lastId, snap
vars == <<live,runnable,records,tokens,written,recorded,runRegion,next,outcome,lastKey,lastId,snap>>
Regions == {"e","t"}
FlowNames == {"f1"}
Keys == Regions \X FlowNames
Toks == {"a","b"}
K == 2
MaxId == 3
NoTokens == [t \in Toks |-> 0]
Range(s) == {s[i] : i \in 1..Len(s)}
Snap == <<Cardinality(recorded), Cardinality(written)>>
Prune(s) == IF Len(s) > K THEN SubSeq(s, Len(s)-K+1, Len(s)) ELSE s
Keep(tk, s) == [t \in Toks |-> IF tk[t] \in Range(s) THEN tk[t] ELSE 0]

Init == /\ live=[k \in Keys |-> FALSE] /\ runnable=[k \in Keys |-> FALSE]
        /\ records=[k \in Keys |-> << >>] /\ tokens=[k \in Keys |-> NoTokens]
        /\ written={} /\ recorded={} /\ runRegion=[i \in 1..MaxId |-> "none"] /\ next=1
        /\ outcome="none" /\ lastKey = <<"e","f1">> /\ lastId=0 /\ snap = <<0,0>>

Create(k, run) ==
  /\ ~live[k] /\ live'=[live EXCEPT ![k]=TRUE] /\ runnable'=[runnable EXCEPT ![k]=run]
  /\ outcome'="created" /\ snap'=Snap
  /\ UNCHANGED <<records,tokens,written,recorded,runRegion,next,lastKey,lastId>>

Delete(k) ==
  /\ live[k] /\ live'=[live EXCEPT ![k]=FALSE]
  /\ records'=[records EXCEPT ![k] = <<>>] /\ tokens'=[tokens EXCEPT ![k]=NoTokens]
  /\ outcome'="deleted" /\ snap'=Snap
  /\ UNCHANGED <<runnable,written,recorded,runRegion,next,lastKey,lastId>>

Start(k, tok, bucketOk, underLimit) ==
  LET replay == tok # "-" /\ tokens[k][tok] # 0
      admit == runnable[k] /\ bucketOk /\ underLimit
      n == next
      newRec == Prune(Append(records[k], n))
      newTok == IF tok = "-" THEN tokens[k] ELSE [tokens[k] EXCEPT ![tok]=n]
  IN /\ live[k] /\ next <= MaxId /\ snap'=Snap
     /\ \/ /\ replay /\ outcome'="replayed"
           /\ UNCHANGED <<live,runnable,records,tokens,written,recorded,runRegion,next,lastKey,lastId>>
        \/ /\ ~replay /\ admit /\ outcome'="ran" /\ lastKey'=k /\ lastId'=n
           /\ records'=[records EXCEPT ![k]=newRec] /\ tokens'=[tokens EXCEPT ![k]=Keep(newTok, newRec)]
           /\ written'=written \cup {n} /\ recorded'=recorded \cup {n}
           /\ runRegion'=[runRegion EXCEPT ![n]=k[1]] /\ next'=n+1
           /\ UNCHANGED <<live,runnable>>
        \/ /\ ~replay /\ ~admit /\ outcome'="refused"
           /\ UNCHANGED <<live,runnable,records,tokens,written,recorded,runRegion,next,lastKey,lastId>>

Next == (\E k \in Keys, r \in BOOLEAN : Create(k, r)) \/ (\E k \in Keys : Delete(k))
        \/ (\E k \in Keys, t \in Toks \cup {"-"}, b, u \in BOOLEAN : Start(k, t, b, u))

TypeOK == /\ live \in [Keys -> BOOLEAN] /\ runnable \in [Keys -> BOOLEAN] /\ next \in 1..(MaxId+1)
          /\ outcome \in {"none","created","deleted","ran","replayed","refused"}
RecordsBelongToLiveFlows == \A k \in Keys : records[k] # <<>> => live[k]
RecordsInOwnRegion == \A k \in Keys : \A i \in 1..Len(records[k]) : runRegion[records[k][i]] = k[1]
ReplayCreatesNoRun == outcome="replayed" => Snap = snap
RefusedRecordsNothing == outcome="refused" => Snap = snap
HistoryBounded == \A k \in Keys : Len(records[k]) <= K
NewestKept == outcome="ran" => records[lastKey][Len(records[lastKey])] = lastId
WritesAreRecorded == written \subseteq recorded
TokensPointToRecords == \A k \in Keys, t \in Toks : tokens[k][t] # 0 => tokens[k][t] \in Range(records[k])
=============================================================================
