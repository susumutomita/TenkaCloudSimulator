------------------------------ MODULE PollyLexicons ------------------------------
EXTENDS Naturals, FiniteSets
VARIABLES phase, store, attrs, prior, priorAttrs, permit, peer, audio
vars == <<phase,store,attrs,prior,priorAttrs,permit,peer,audio>>
Names == {"a","b"}
Docs == {"ipa","x-sampa"}
Cap == 1
Alphabet(d) == d
Used(s) == Cardinality({n \in Names : s[n] # "none"})
Empty == [n \in Names |-> "none"]

Init == /\ phase="ready" /\ store=Empty /\ attrs=Empty /\ prior=Empty /\ priorAttrs=Empty
        /\ permit=FALSE /\ peer=Empty /\ audio="none"

Room(n) == store[n] # "none" \/ Used(store) < Cap

Put(n,d,auth,valid,durable) ==
  LET allowed == Room(n) /\ valid /\ durable /\ auth = "allow"
      okPut == auth="allow" /\ valid /\ durable /\ Room(n)
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=store /\ priorAttrs'=attrs /\ permit'=allowed
     /\ store'=IF okPut THEN [store EXCEPT ![n]=d] ELSE store
     /\ attrs'=IF okPut THEN [attrs EXCEPT ![n]=Alphabet(d)] ELSE attrs
     /\ UNCHANGED <<peer,audio>>

Delete(n,auth,durable) ==
  LET exists == store[n] # "none" /\ durable /\ auth = "allow"
      okDelete == auth="allow" /\ durable /\ store[n] # "none"
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=store /\ priorAttrs'=attrs /\ permit'=exists
     /\ store'=IF okDelete THEN [store EXCEPT ![n]="none"] ELSE store
     /\ attrs'=IF okDelete THEN [attrs EXCEPT ![n]="none"] ELSE attrs
     /\ UNCHANGED <<peer,audio>>

Synthesize == /\ phase="ready" /\ phase'="finished" /\ prior'=store /\ priorAttrs'=attrs
              /\ permit'=FALSE /\ audio'="none" /\ UNCHANGED <<store,attrs,peer>>

Reopen == /\ phase="finished" /\ phase'="ready" /\ UNCHANGED <<store,attrs,prior,priorAttrs,permit,peer,audio>>

Next == (\E n \in Names, d \in Docs, a \in {"allow","deny"}, v,s \in BOOLEAN : Put(n,d,a,v,s))
        \/ (\E n \in Names, a \in {"allow","deny"}, s \in BOOLEAN : Delete(n,a,s))
        \/ Synthesize \/ Reopen \/ UNCHANGED vars

TypeOK == /\ phase \in {"ready","finished"} /\ permit \in BOOLEAN /\ audio \in {"none","mp3"}
          /\ \A n \in Names : store[n] \in Docs \cup {"none"} /\ attrs[n] \in Docs \cup {"none"}
DerivedAttributes == \A n \in Names : (store[n] = "none" => attrs[n] = "none") /\ (store[n] # "none" => attrs[n] = Alphabet(store[n]))
LexiconCap == Used(store) <= Cap
RefusedFrame == (phase="finished" /\ ~permit) => (store=prior /\ attrs=priorAttrs)
RegionIsolation == peer=Empty
NoSynthesis == audio="none"
=============================================================================
