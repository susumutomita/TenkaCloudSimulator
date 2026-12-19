---------------------- MODULE RedshiftDataStatements ----------------------
EXTENDS Naturals, FiniteSets
\* One cluster in Region r1 created at time 0; the peer Region r2 has none.
\* Times are abstract steps: provisioning P, client-token lifetime L and
\* statement retention R keep the documented order L < R.
CONSTANTS P, L, R, MaxTime, MaxStatements
VARIABLES now, cluster, stmts, nextId, before, lastOp, shown
vars == <<now, cluster, stmts, nextId, before, lastOp, shown>>
Owners == {"a", "b"}
Regions == {"r1", "r2"}
Values == {1, 2}
Op(k) == [k |-> k, o |-> "-", g |-> "-", id |-> 0]
Init == /\ now = 0 /\ cluster = TRUE /\ stmts = {} /\ nextId = 1
        /\ before = {} /\ lastOp = Op("none") /\ shown = 0

Tick == /\ now < MaxTime /\ now' = now + 1 /\ lastOp' = Op("tick") /\ shown' = 0
        /\ before' = stmts
        /\ UNCHANGED <<cluster, stmts, nextId>>

DeleteCluster == /\ cluster /\ cluster' = FALSE /\ lastOp' = Op("delete") /\ shown' = 0
                 /\ before' = stmts
                 /\ UNCHANGED <<now, stmts, nextId>>

Live(s) == now < s.created + R
Replayed(o, g, tok) == tok = "t" /\ \E s \in stmts : s.owner = o /\ s.region = g /\ s.token = "t" /\ now < s.created + L

Execute(o, g, allow, valid, dbOk, v, tok) ==
  LET available == cluster /\ g = "r1" /\ now >= P
      ok == allow /\ valid /\ available
      record == [id |-> nextId, owner |-> o, region |-> g, created |-> now, token |-> tok, query |-> v,
                 allowed |-> allow, sqlOk |-> valid, avail |-> available, dbOk |-> dbOk,
                 status |-> IF dbOk THEN "FINISHED" ELSE "FAILED",
                 result |-> IF dbOk THEN v ELSE 0]
  IN /\ before' = stmts /\ shown' = 0
     /\ IF ~ok
          THEN /\ lastOp' = Op("refused") /\ UNCHANGED <<stmts, nextId>>
          ELSE IF Replayed(o, g, tok)
            THEN /\ lastOp' = Op("replay") /\ UNCHANGED <<stmts, nextId>>
            ELSE /\ nextId <= MaxStatements /\ lastOp' = Op("execute")
                 /\ stmts' = {s \in stmts : Live(s)} \cup {record}
                 /\ nextId' = nextId + 1
     /\ UNCHANGED <<now, cluster>>

Read(o, g, id) ==
  /\ shown' = IF \E s \in stmts : s.id = id /\ s.owner = o /\ s.region = g /\ Live(s)
                THEN id ELSE 0
  /\ lastOp' = [k |-> "read", o |-> o, g |-> g, id |-> id]
  /\ before' = stmts
  /\ UNCHANGED <<now, cluster, stmts, nextId>>

Cancel(id) ==
  /\ before' = stmts /\ lastOp' = Op("cancel") /\ shown' = 0
  /\ stmts' = stmts
  /\ UNCHANGED <<now, cluster, nextId>>

Next == Tick \/ DeleteCluster
        \* Statements are run by owner a; owner b only reads, which is enough to
        \* observe ownership. Token replay is scoped to one owner either way.
        \/ (\E g \in Regions, a, va, d \in BOOLEAN, v \in Values, t \in {"none", "t"} :
              Execute("a", g, a, va, d, v, t))
        \/ (\E o \in Owners, g \in Regions, id \in 1..MaxStatements : Read(o, g, id))
        \/ (\E id \in 1..MaxStatements : Cancel(id))

TypeOK == /\ now \in 0..MaxTime /\ cluster \in BOOLEAN /\ nextId \in 1..(MaxStatements + 1)
          /\ shown \in 0..MaxStatements /\ \A s \in stmts : s.result \in 0..2
AvailableOnly == \A s \in stmts : s.avail /\ s.region = "r1" /\ s.created >= P
AuthorizedOnly == \A s \in stmts : s.allowed
SupportedOnly == \A s \in stmts : s.sqlOk
RefusedFrame == lastOp.k \in {"refused", "replay", "cancel"} => stmts = before
ResultFaithful == \A s \in stmts :
  /\ s.status \in {"FINISHED", "FAILED"}
  /\ s.status = "FINISHED" => s.dbOk /\ s.result = s.query
  /\ s.status = "FAILED" => ~s.dbOk /\ s.result = 0
OwnerScopedRead == (lastOp.k = "read" /\ shown # 0) =>
  \E s \in stmts : s.id = shown /\ s.id = lastOp.id /\ s.owner = lastOp.o /\ s.region = lastOp.g /\ Live(s)
TokenOnce == \A s1, s2 \in stmts :
  (s1.id # s2.id /\ s1.token = "t" /\ s2.token = "t" /\ s1.owner = s2.owner /\ s1.region = s2.region) =>
    (s1.created >= s2.created + L \/ s2.created >= s1.created + L)
=============================================================================
