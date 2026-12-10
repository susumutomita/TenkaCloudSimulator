------------------------------ MODULE PollyLexicons ------------------------------
EXTENDS Naturals, FiniteSets
VARIABLES phase, legacy, origin, store, attrs, prior, priorAttrs, permit, target, audio
vars == <<phase,legacy,origin,store,attrs,prior,priorAttrs,permit,target,audio>>
Regions == {"r1","r2"}
Names == {"a","b"}
Docs == {"ipa","x-sampa"}
Cap == 1
Alphabet(d) == d
EmptyAll == [r \in Regions |-> [n \in Names |-> "none"]]
Used(s,r) == Cardinality({n \in Names : s[r][n] # "none"})
AttrsOf(s) == [r \in Regions |-> [n \in Names |-> IF s[r][n] = "none" THEN "none" ELSE Alphabet(s[r][n])]]
Write(s,r,n,v) == [s EXCEPT ![r][n] = v]
LegacySet == {f \in [Regions -> [Names -> Docs \cup {"none"}]] : \A r \in Regions : Used(f,r) <= Cap}

\* A database written by an earlier release holds its lexicons as legacy rows.
Init == /\ phase="init" /\ legacy \in LegacySet /\ origin=legacy
        /\ store=EmptyAll /\ attrs=EmptyAll /\ prior=EmptyAll /\ priorAttrs=EmptyAll
        /\ permit=FALSE /\ target="r1" /\ audio="none"

Migrate == /\ phase="init" /\ phase'="migrated"
           /\ store'=legacy /\ attrs'=AttrsOf(legacy) /\ legacy'=EmptyAll
           /\ UNCHANGED <<origin,prior,priorAttrs,permit,target,audio>>

Settle == /\ phase="migrated" /\ phase'="ready" /\ UNCHANGED <<legacy,origin,store,attrs,prior,priorAttrs,permit,target,audio>>

Room(r,n) == store[r][n] # "none" \/ Used(store,r) < Cap

Put(r,n,d,auth,valid,durable) ==
  LET allowed == Room(r,n) /\ valid /\ durable /\ auth = "allow"
      okPut == auth="allow" /\ valid /\ durable /\ Room(r,n)
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=store /\ priorAttrs'=attrs /\ permit'=allowed /\ target'=r
     /\ store'=IF okPut THEN Write(store,r,n,d) ELSE store
     /\ attrs'=IF okPut THEN Write(attrs,r,n,Alphabet(d)) ELSE attrs
     /\ UNCHANGED <<legacy,origin,audio>>

Delete(r,n,auth,durable) ==
  LET exists == store[r][n] # "none" /\ durable /\ auth = "allow"
      okDelete == auth="allow" /\ durable /\ store[r][n] # "none"
  IN /\ phase="ready" /\ phase'="finished" /\ prior'=store /\ priorAttrs'=attrs /\ permit'=exists /\ target'=r
     /\ store'=IF okDelete THEN Write(store,r,n,"none") ELSE store
     /\ attrs'=IF okDelete THEN Write(attrs,r,n,"none") ELSE attrs
     /\ UNCHANGED <<legacy,origin,audio>>

Synthesize == /\ phase="ready" /\ phase'="finished" /\ prior'=store /\ priorAttrs'=attrs
              /\ permit'=FALSE /\ audio'="none" /\ UNCHANGED <<legacy,origin,store,attrs,target>>

Reopen == /\ phase="finished" /\ phase'="ready" /\ UNCHANGED <<legacy,origin,store,attrs,prior,priorAttrs,permit,target,audio>>

Next == Migrate \/ Settle
        \/ (\E r \in Regions, n \in Names, d \in Docs, a \in {"allow","deny"}, v,s \in BOOLEAN : Put(r,n,d,a,v,s))
        \/ (\E r \in Regions, n \in Names, a \in {"allow","deny"}, s \in BOOLEAN : Delete(r,n,a,s))
        \/ Synthesize \/ Reopen \/ UNCHANGED vars

TypeOK == /\ phase \in {"init","migrated","ready","finished"} /\ permit \in BOOLEAN /\ audio \in {"none","mp3"}
          /\ target \in Regions
          /\ \A r \in Regions, n \in Names : store[r][n] \in Docs \cup {"none"} /\ attrs[r][n] \in Docs \cup {"none"}
MigrationComplete == phase="migrated" => store=origin
\* Only legacy rows that the previous release could have written are modelled.
\* A damaged row (unreadable, or content that release could not have stored) is
\* kept in place by start-up and never served; such rows are outside this model.
LegacyMoved == phase # "init" => legacy=EmptyAll
DerivedAttributes == attrs=AttrsOf(store)
RegionFrame == phase="finished" => \A r \in Regions : r # target => (store[r]=prior[r] /\ attrs[r]=priorAttrs[r])
LexiconCap == \A r \in Regions : Used(store,r) <= Cap
RefusedFrame == (phase="finished" /\ ~permit) => (store=prior /\ attrs=priorAttrs)
NoSynthesis == audio="none"
=============================================================================
