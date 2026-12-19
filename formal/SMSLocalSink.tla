---------------------------- MODULE SMSLocalSink ----------------------------
EXTENDS Naturals, FiniteSets
CONSTANTS MaxMessages, Hour, MaxClock
VARIABLES senders, pool, members, sink, clock, fb, fbAt, requested, shown, seen, prior, permit
vars == <<senders,pool,members,sink,clock,fb,fbAt,requested,shown,seen,prior,permit>>
Senders == {"s1","s2"}
Country == [s1 |-> "AT", s2 |-> "DE"]
Dest == [atOK |-> [c |-> "AT", ok |-> TRUE, sim |-> TRUE], atFail |-> [c |-> "AT", ok |-> FALSE, sim |-> TRUE],
         deOK |-> [c |-> "DE", ok |-> TRUE, sim |-> TRUE], real |-> [c |-> "AT", ok |-> TRUE, sim |-> FALSE]]
Dests == {"atOK","atFail","deOK","real"}
Gates == {"allow","deny","implicit","fault"}
Snap == <<senders,pool,members,sink,fb,fbAt,requested>>
Init == /\ senders={} /\ pool=FALSE /\ members={} /\ sink={} /\ clock=0 /\ fb="none" /\ fbAt=0
        /\ requested=FALSE /\ shown="-" /\ seen=[fb |-> "none", at |-> 0, clock |-> 0]
        /\ prior = << {}, FALSE, {}, {}, "none", 0, FALSE >> /\ permit=TRUE

\* One write: it is applied only when the caller is allowed, storage holds (no fault) and the guard is met.
Write(g,guard,s2,p2,m2,k2,f2,a2,r2) ==
  LET ok == g="allow" /\ guard
  IN /\ prior'=Snap
     /\ permit'=(g="allow" /\ guard)
     /\ senders'=(IF ok THEN s2 ELSE senders)
     /\ pool'=(IF ok THEN p2 ELSE pool)
     /\ members'=(IF ok THEN m2 ELSE members)
     /\ sink'=(IF ok THEN k2 ELSE sink)
     /\ fb'=(IF ok THEN f2 ELSE fb)
     /\ fbAt'=(IF ok THEN a2 ELSE fbAt)
     /\ requested'=(IF ok THEN r2 ELSE requested)
     /\ UNCHANGED <<clock,shown,seen>>

Request(s,g) == Write(g, s \notin senders, senders \cup {s},pool,members,sink,fb,fbAt,requested)
Release(s,g) == Write(g, s \in senders /\ s \notin members, senders \ {s},pool,members,sink,fb,fbAt,requested)
CreatePool(s,g) == Write(g, ~pool /\ s \in senders, senders,TRUE,{s},sink,fb,fbAt,requested)
Associate(s,g) == Write(g, pool /\ s \in senders /\ s \notin members, senders,pool,members \cup {s},sink,fb,fbAt,requested)
Disassociate(s,g) == Write(g, pool /\ s \in members /\ Cardinality(members) > 1, senders,pool,members \ {s},sink,fb,fbAt,requested)
DeletePool(g) == Write(g, pool, senders,FALSE,{},sink,fb,fbAt,requested)

Stored(s,dst) == [n |-> Cardinality(sink)+1, sender |-> s, dst |-> dst, ok |-> Dest[dst].ok]
Accept(g,guard,s,dst,feedback) ==
  LET first == sink={}
  IN Write(g, guard /\ Dest[dst].sim /\ Cardinality(sink) < MaxMessages, senders,pool,members,sink \cup {Stored(s,dst)},
           IF first THEN (IF feedback THEN "unset" ELSE "none") ELSE fb, IF first THEN clock ELSE fbAt,
           IF first THEN feedback ELSE requested)
SendSender(s,dst,feedback,g) == Accept(g, s \in senders /\ Country[s]=Dest[dst].c, s,dst,feedback)
PoolSenders(dst) == {s \in members : Country[s]=Dest[dst].c}
SendPool(dst,feedback,g) ==
  IF pool /\ PoolSenders(dst) # {} THEN Accept(g, TRUE, CHOOSE s \in PoolSenders(dst) : TRUE, dst,feedback)
  ELSE Accept(g, FALSE, "s1",dst,feedback)
PutFeedback(v,g) == Write(g, sink # {} /\ fb # "none", senders,pool,members,sink,v,clock,requested)

Effective == IF sink={} THEN "-" ELSE IF fb="none" THEN "NOT_REQUESTED" ELSE IF fb # "unset" THEN fb
             ELSE IF clock >= fbAt + Hour THEN "FAILED" ELSE "PENDING"
Read == /\ shown'=Effective /\ seen'=[fb |-> fb, at |-> fbAt, clock |-> clock]
        /\ UNCHANGED <<senders,pool,members,sink,clock,fb,fbAt,requested,prior,permit>>
Tick == /\ clock < MaxClock /\ clock'=clock+1
        /\ UNCHANGED <<senders,pool,members,sink,fb,fbAt,requested,shown,seen,prior,permit>>

Next == \/ \E s \in Senders, g \in Gates :
              Request(s,g) \/ Release(s,g) \/ CreatePool(s,g) \/ Associate(s,g) \/ Disassociate(s,g)
        \/ \E g \in Gates : DeletePool(g)
        \/ \E s \in Senders, dst \in Dests, f \in BOOLEAN, g \in Gates : SendSender(s,dst,f,g)
        \/ \E dst \in Dests, f \in BOOLEAN, g \in Gates : SendPool(dst,f,g)
        \/ \E v \in {"RECEIVED","FAILED"}, g \in Gates : PutFeedback(v,g)
        \/ Read \/ Tick

TypeOK == /\ senders \subseteq Senders /\ members \subseteq Senders /\ pool \in BOOLEAN /\ permit \in BOOLEAN
          /\ clock \in 0..MaxClock /\ fb \in {"none","unset","RECEIVED","FAILED"}
          /\ shown \in {"-","NOT_REQUESTED","PENDING","RECEIVED","FAILED"}
RefusedWriteFrame == ~permit => Snap=prior
MembersAreSenders == members \subseteq senders
PoolNeverEmpty == pool => members # {}
NoMembersWithoutPool == ~pool => members={}
SinkOnlySimulatorNumbers == \A m \in sink : Dest[m.dst].sim
DocumentedOutcome == \A m \in sink : m.ok=Dest[m.dst].ok
SenderOfDestinationCountry == \A m \in sink : Country[m.sender]=Dest[m.dst].c
SinkBound == Cardinality(sink) <= MaxMessages
FeedbackOnlyWhenRequested == fb \in {"RECEIVED","FAILED"} => requested
FeedbackFailsAtTheHour == (seen.fb="unset" /\ seen.clock >= seen.at + Hour) => shown="FAILED"
FeedbackPendingBeforeTheHour == (seen.fb="unset" /\ seen.clock < seen.at + Hour) => shown="PENDING"
ExplicitFeedbackKept == seen.fb \in {"RECEIVED","FAILED"} => shown=seen.fb
=============================================================================
