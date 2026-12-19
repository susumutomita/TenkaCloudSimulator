------------------------- MODULE LocationGeofenceEvents -------------------------
\* Bounded model of Amazon Location geofence evaluation in
\* internal/aws/catalog/location_geofence.go and location_tracker.go: two
\* Regions, one device, two geofences, a clock of MaxClock steps, membership
\* kept Retention steps after the device's latest update, a log of MaxEvents
\* events per Region and a budget of MaxPositions stored positions.
EXTENDS Naturals, FiniteSets
CONSTANTS MaxClock, Retention, MaxEvents, MaxPositions
VARIABLES fences, inside, updated, log, positions, clock,
          last, permit, region, emitted, changed, peerChanged,
          snapInside, snapUpdated, snapClock, snapFences, snapHolds
vars == <<fences, inside, updated, log, positions, clock, last, permit, region, emitted, changed, peerChanged,
          snapInside, snapUpdated, snapClock, snapFences, snapHolds>>
state == <<fences, inside, updated, log, positions>>
Regions == {"east", "tokyo"}
Fences == {"dock", "gate"}
Results == {"none", "evaluated", "refused", "fenced", "tick"}
Min(a, b) == IF a < b THEN a ELSE b

Init == /\ fences = [r \in Regions |-> {}] /\ inside = [r \in Regions |-> {}] /\ updated = [r \in Regions |-> 0]
        /\ log = [r \in Regions |-> 0] /\ positions = [r \in Regions |-> 0] /\ clock = 0
        /\ last = "none" /\ permit = TRUE /\ region = "east" /\ emitted = {} /\ changed = FALSE /\ peerChanged = FALSE
        /\ snapInside = {} /\ snapUpdated = 0 /\ snapClock = 0 /\ snapFences = {} /\ snapHolds = {}

Peer(r) == \E o \in Regions \ {r} : fences'[o] # fences[o] \/ inside'[o] # inside[o] \/ log'[o] # log[o] \/ positions'[o] # positions[o]

\* PutGeofence or BatchDeleteGeofence: membership is left as it is.
Fence(r, f, put) ==
  /\ fences' = [fences EXCEPT ![r] = IF put THEN @ \cup {f} ELSE @ \ {f}]
  /\ last' = "fenced" /\ region' = r /\ emitted' = {} /\ changed' = (fences' # fences)
  /\ UNCHANGED <<inside, updated, log, positions, clock, permit, snapInside, snapUpdated, snapClock, snapFences, snapHolds>>
  /\ peerChanged' = Peer(r)

Tick == /\ clock < MaxClock /\ clock' = clock + 1 /\ last' = "tick" /\ emitted' = {} /\ changed' = FALSE /\ peerChanged' = FALSE
        /\ UNCHANGED <<fences, inside, updated, log, positions, permit, region, snapInside, snapUpdated, snapClock, snapFences, snapHolds>>

\* BatchEvaluateGeofences or a BatchUpdateDevicePosition on a linked tracker:
\* authorized first, validated, then evaluated in one transaction; store marks
\* a stored tracker position, which the position budget bounds.
Evaluate(r, holds, allowed, valid, store) ==
  LET previous == IF clock < updated[r] + Retention THEN inside[r] ELSE {}
      exits == {[kind |-> "EXIT", fence |-> f] : f \in (previous \cap fences[r]) \ holds}
      enters == {[kind |-> "ENTER", fence |-> f] : f \in holds \ previous}
      ok == allowed /\ valid /\ (~store \/ positions[r] < MaxPositions)
  IN /\ permit' = (allowed /\ valid) /\ region' = r
     /\ snapInside' = inside[r] /\ snapUpdated' = updated[r] /\ snapClock' = clock /\ snapFences' = fences[r] /\ snapHolds' = holds
     /\ IF ok
        THEN /\ inside' = [inside EXCEPT ![r] = holds] /\ updated' = [updated EXCEPT ![r] = clock]
             /\ log' = [log EXCEPT ![r] = Min(@ + Cardinality(exits \cup enters), MaxEvents)]
             /\ positions' = [positions EXCEPT ![r] = IF store THEN @ + 1 ELSE @]
             /\ emitted' = exits \cup enters /\ last' = "evaluated"
        ELSE /\ UNCHANGED <<inside, updated, log, positions>> /\ emitted' = {} /\ last' = "refused"
     /\ changed' = (<<inside', updated', log', positions'>> # <<inside, updated, log, positions>>)
     /\ UNCHANGED <<fences, clock>>
     /\ peerChanged' = Peer(r)

\* BatchDeleteDevicePositionHistory frees the position budget.
Forget(r) == /\ positions' = [positions EXCEPT ![r] = 0] /\ last' = "fenced" /\ region' = r /\ emitted' = {}
             /\ changed' = (positions' # positions)
             /\ UNCHANGED <<fences, inside, updated, log, clock, permit, snapInside, snapUpdated, snapClock, snapFences, snapHolds>>
             /\ peerChanged' = Peer(r)

\* Requests act on the east Region; tokyo is the peer whose state must not move.
Next == \/ \E f \in Fences, put \in BOOLEAN : Fence("east", f, put)
        \/ Tick
        \/ Forget("east")
        \/ \E holds \in SUBSET Fences, a, v, s \in BOOLEAN : holds \subseteq fences["east"] /\ Evaluate("east", holds, a, v, s)

TypeOK == /\ \A r \in Regions : fences[r] \subseteq Fences /\ inside[r] \subseteq Fences /\ updated[r] \in 0..MaxClock
                              /\ log[r] \in Nat /\ positions[r] \in Nat
          /\ clock \in 0..MaxClock /\ last \in Results /\ permit \in BOOLEAN
\* The events of an evaluation are exactly the documented transitions: EXIT for
\* each existing geofence left, ENTER for each geofence entered, against the
\* membership kept for Retention after the latest update.
Expected == LET previous == IF snapClock < snapUpdated + Retention THEN snapInside ELSE {}
            IN {[kind |-> "EXIT", fence |-> f] : f \in (previous \cap snapFences) \ snapHolds}
               \cup {[kind |-> "ENTER", fence |-> f] : f \in snapHolds \ previous}
TransitionEvents == last = "evaluated" => emitted = Expected
MembershipCurrent == last = "evaluated" => inside[region] = snapHolds /\ updated[region] = snapClock
RefusedFrame == last = "refused" => ~changed /\ emitted = {}
AuthorizedEvaluation == last = "evaluated" => permit
EventBound == \A r \in Regions : log[r] <= MaxEvents
PositionBudget == \A r \in Regions : positions[r] <= MaxPositions
RegionIsolation == ~peerChanged
=============================================================================
