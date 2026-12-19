------------------------ MODULE DeviceFarmDevicePools ------------------------
\* AWS Device Farm projects and device pools in one team store. A request is
\* signed for us-west-2 or another Region, allowed or denied, and an update may
\* name maxDevices and clearMaxDevices together. last records the most recent
\* request's guards and whether it changed the stored state.
EXTENDS Naturals, FiniteSets
CONSTANTS Projects, Pools, Limit
None == "none"
VARIABLES live, owner, capped, last
vars == <<live, owner, capped, last>>

Init == /\ live = {} /\ owner = [d \in Pools |-> None] /\ capped = [d \in Pools |-> FALSE]
        /\ last = [west |-> TRUE, allowed |-> TRUE, both |-> FALSE, changed |-> FALSE]

PoolsOf(p) == {d \in Pools : owner[d] = p}

\* Admission of a request: the Region binding comes before authorization.
Admit(west, allowed) == west /\ allowed

Record(west, allowed, both, l2, o2, c2) ==
  last' = [west |-> west, allowed |-> allowed, both |-> both,
           changed |-> (l2 # live \/ o2 # owner \/ c2 # capped)]

CreateProject(p, west, allowed) ==
  LET ok == Admit(west, allowed) /\ p \notin live
      l2 == IF ok THEN live \cup {p} ELSE live
  IN /\ live' = l2 /\ UNCHANGED <<owner, capped>> /\ Record(west, allowed, FALSE, l2, owner, capped)

\* DeleteProject also deletes the project's pools in the same transaction.
DeleteProject(p, west, allowed) ==
  LET ok == Admit(west, allowed) /\ p \in live
      l2 == IF ok THEN live \ {p} ELSE live
      o2 == IF ok THEN [d \in Pools |-> IF owner[d] = p THEN None ELSE owner[d]] ELSE owner
      c2 == IF ok THEN [d \in Pools |-> IF owner[d] = p THEN FALSE ELSE capped[d]] ELSE capped
  IN /\ live' = l2 /\ owner' = o2 /\ capped' = c2 /\ Record(west, allowed, FALSE, l2, o2, c2)

\* CreateDevicePool needs a live project with fewer than Limit pools.
CreatePool(d, p, max, west, allowed) ==
  LET ok == Admit(west, allowed) /\ owner[d] = None /\ p \in live /\ Cardinality(PoolsOf(p)) < Limit
      o2 == IF ok THEN [owner EXCEPT ![d] = p] ELSE owner
      c2 == IF ok THEN [capped EXCEPT ![d] = max] ELSE capped
  IN /\ owner' = o2 /\ capped' = c2 /\ UNCHANGED live /\ Record(west, allowed, FALSE, live, o2, c2)

\* UpdateDevicePool: maxDevices sets the cap, clearMaxDevices removes it, and
\* naming both is refused.
UpdatePool(d, setMax, clear, west, allowed) ==
  LET both == setMax /\ clear
      ok == Admit(west, allowed) /\ owner[d] # None /\ ~both
      c2 == IF ok /\ setMax THEN [capped EXCEPT ![d] = TRUE]
            ELSE IF ok /\ clear THEN [capped EXCEPT ![d] = FALSE] ELSE capped
  IN /\ capped' = c2 /\ UNCHANGED <<live, owner>> /\ Record(west, allowed, both, live, owner, c2)

DeletePool(d, west, allowed) ==
  LET ok == Admit(west, allowed) /\ owner[d] # None
      o2 == IF ok THEN [owner EXCEPT ![d] = None] ELSE owner
      c2 == IF ok THEN [capped EXCEPT ![d] = FALSE] ELSE capped
  IN /\ owner' = o2 /\ capped' = c2 /\ UNCHANGED live /\ Record(west, allowed, FALSE, live, o2, c2)

Next == \E w, a \in BOOLEAN :
          \/ \E p \in Projects : CreateProject(p, w, a) \/ DeleteProject(p, w, a)
          \/ \E d \in Pools, p \in Projects, m \in BOOLEAN : CreatePool(d, p, m, w, a)
          \/ \E d \in Pools, s, c \in BOOLEAN : UpdatePool(d, s, c, w, a)
          \/ \E d \in Pools : DeletePool(d, w, a)

TypeOK == /\ live \subseteq Projects /\ owner \in [Pools -> Projects \cup {None}]
          /\ capped \in [Pools -> BOOLEAN]
PoolsHaveLiveProject == \A d \in Pools : owner[d] # None => owner[d] \in live
PoolLimit == \A p \in Projects : Cardinality(PoolsOf(p)) <= Limit
DeniedChangesNothing == ~last.allowed => ~last.changed
OtherRegionChangesNothing == ~last.west => ~last.changed
BothMaxMembersChangeNothing == last.both => ~last.changed
RemovedPoolHasNoCap == \A d \in Pools : owner[d] = None => ~capped[d]
=============================================================================
