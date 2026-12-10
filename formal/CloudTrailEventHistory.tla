----------------------- MODULE CloudTrailEventHistory -----------------------
EXTENDS Naturals, FiniteSets
CONSTANTS Regions, MaxClock, MaxSeq, Retention, Limit
VARIABLES now, stored, next, before, req, shown, asked, lookedAt, trail, prior, op, permit
vars == <<now,stored,next,before,req,shown,asked,lookedAt,trail,prior,op,permit>>
NoRequest == [status |-> "none", region |-> "none", seq |-> 0]
In(set,r) == {e \in set : e.region = r}
Init == /\ now=0 /\ stored={} /\ next=1 /\ before={}
        /\ req=NoRequest /\ shown={} /\ asked="none" /\ lookedAt=0
        /\ trail=[r \in Regions |-> "absent"] /\ prior=[r \in Regions |-> "absent"]
        /\ op=[region |-> "none"] /\ permit=FALSE

\* The event history and the trails share no state in the simulator, so the
\* model explores each on its own: requests run before any trail exists.
NoTrail == \A r \in Regions : trail[r]="absent" /\ prior[r]="absent"
NoHistory == stored={} /\ next=1 /\ now=0 /\ shown={} /\ asked="none"

Tick == /\ NoTrail /\ now < MaxClock /\ now'=now+1 /\ req'=NoRequest
        /\ UNCHANGED <<stored,next,before,shown,asked,lookedAt,trail,prior,op,permit>>

\* One executed catalog request in Region r. A 5xx response stores nothing.
Record(r,status) ==
  LET e == [seq |-> next, region |-> r, time |-> now]
      written == status \in {"ok","refused"}
      target == r
      live == {x \in stored \cup {[e EXCEPT !.region=target]} : x.region # r \/ x.time + Retention >= now}
      mine == In(live,r)
      oldest == CHOOSE x \in mine : \A y \in mine : x.seq <= y.seq
      kept == IF Cardinality(mine) > Limit THEN live \ {oldest} ELSE live
  IN /\ NoTrail /\ next <= MaxSeq /\ before'=stored
     /\ req'=[status |-> status, region |-> r, seq |-> next]
     /\ next'=next+1
     /\ stored'=IF written THEN kept ELSE stored
     /\ UNCHANGED <<now,shown,asked,lookedAt,trail,prior,op,permit>>

\* LookupEvents in Region r, evaluated at the engine clock.
Lookup(r) == /\ NoTrail
             /\ shown'={e \in stored : e.region = r /\ e.time + Retention >= now}
             /\ asked'=r /\ lookedAt'=now /\ req'=NoRequest
             /\ UNCHANGED <<now,stored,next,before,trail,prior,op,permit>>

CreateTrail(r) == /\ NoHistory /\ trail[r]="absent" /\ trail'=[trail EXCEPT ![r]="off"] /\ prior'=trail'
                  /\ op'=[region |-> "none"] /\ req'=NoRequest
                  /\ UNCHANGED <<now,stored,next,before,shown,asked,lookedAt,permit>>

\* StartLogging or StopLogging on the trail of Region r.
SetLogging(r,on,decision) ==
  LET allowed == decision="allow"
      present == trail[r] # "absent"
      ok == allowed /\ present
      scope == {r}
  IN /\ NoHistory /\ prior'=trail /\ op'=[region |-> r] /\ req'=NoRequest
     /\ permit'=(decision="allow" /\ trail[r] # "absent")
     /\ trail'=IF ok THEN [s \in Regions |-> IF s \in scope THEN (IF on THEN "on" ELSE "off") ELSE trail[s]] ELSE trail
     /\ UNCHANGED <<now,stored,next,before,shown,asked,lookedAt>>

Next == Tick \/ (\E r \in Regions, s \in {"ok","refused","failed"} : Record(r,s))
             \/ (\E r \in Regions : Lookup(r) \/ CreateTrail(r))
             \/ (\E r \in Regions, on \in BOOLEAN, d \in {"allow","deny","implicit"} : SetLogging(r,on,d))
             \/ UNCHANGED vars

TypeOK == /\ now \in 0..MaxClock /\ next \in 1..(MaxSeq+1) /\ permit \in BOOLEAN
          /\ \A e \in stored : e.seq \in 1..MaxSeq /\ e.region \in Regions /\ e.time \in 0..MaxClock
          /\ \A r \in Regions : trail[r] \in {"absent","off","on"}
ExecutedRequestRecorded == req.status \in {"ok","refused"} =>
    \E e \in stored : e.seq = req.seq /\ e.region = req.region /\ e.time = now
FailedRequestFrame == req.status = "failed" => stored = before
RecordRegionFrame == req.status # "none" =>
    {e \in stored : e.region # req.region} = {e \in before : e.region # req.region}
BoundedHistory == \A r \in Regions : Cardinality(In(stored,r)) <= Limit
LookupRegion == \A e \in shown : e.region = asked
LookupWindow == \A e \in shown : e.time + Retention >= lookedAt
LoggingRefusalFrame == (op.region # "none" /\ ~permit) => trail = prior
LoggingRegionFrame == op.region # "none" => \A s \in Regions : s # op.region => trail[s] = prior[s]
=============================================================================
