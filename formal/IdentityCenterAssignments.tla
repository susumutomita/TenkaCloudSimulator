--------------------- MODULE IdentityCenterAssignments ---------------------
EXTENDS Naturals, FiniteSets
CONSTANTS Principals, MaxTime, Step, Outstanding
VARIABLES now, rows, set, prior, priorSet, permit
vars == <<now,rows,set,prior,priorSet,permit>>
None == MaxTime + Step + 1
Absent == [made |-> None, active |-> None, asked |-> None, removed |-> None]
Exists(r) == r.made # None
Live(r, t) == Exists(r) /\ (r.removed = None \/ r.removed > t)
Listed(r, t) == Live(r, t) /\ r.active <= t
Pending(t) == {p \in Principals : Exists(rows[p]) /\ rows[p].active > t}

Init == /\ now=0 /\ rows=[p \in Principals |-> Absent] /\ set="present"
        /\ prior=rows /\ priorSet=set /\ permit=TRUE

Tick == /\ now < MaxTime /\ now'=now+1 /\ prior'=rows /\ priorSet'=set /\ permit'=TRUE
        /\ UNCHANGED <<rows,set>>

Create(p, allowed) ==
  LET free == ~Live(rows[p], now)
      room == Cardinality(Pending(now)) < Outstanding
      ok == allowed /\ set="present" /\ free /\ room
  IN /\ prior'=rows /\ priorSet'=set
     /\ permit'=(allowed /\ set="present" /\ ~Live(rows[p], now) /\ Cardinality(Pending(now)) < Outstanding)
     /\ rows'=IF ok THEN [rows EXCEPT ![p]=[made |-> now, active |-> now+Step, asked |-> None, removed |-> None]] ELSE rows
     /\ UNCHANGED <<now,set>>

Delete(p, allowed) ==
  LET created == rows[p].active <= now
      ok == allowed /\ set="present" /\ Live(rows[p], now) /\ created /\ rows[p].removed=None
  IN /\ prior'=rows /\ priorSet'=set
     /\ permit'=(allowed /\ set="present" /\ Live(rows[p], now) /\ rows[p].active <= now /\ rows[p].removed=None)
     /\ rows'=IF ok THEN [rows EXCEPT ![p].asked=now, ![p].removed=now+Step] ELSE rows
     /\ UNCHANGED <<now,set>>

DeleteSet(allowed) ==
  LET unused == \A p \in Principals : ~Live(rows[p], now)
      ok == allowed /\ set="present" /\ unused
  IN /\ prior'=rows /\ priorSet'=set
     /\ permit'=(allowed /\ set="present" /\ \A p \in Principals : ~Live(rows[p], now))
     /\ set'=IF ok THEN "deleted" ELSE set
     /\ rows'=IF ok THEN [p \in Principals |-> IF Live(rows[p], now) THEN rows[p] ELSE Absent] ELSE rows
     /\ UNCHANGED now

Next == Tick \/ (\E p \in Principals, a \in BOOLEAN : Create(p,a) \/ Delete(p,a))
             \/ (\E a \in BOOLEAN : DeleteSet(a))

Times == 0..(MaxTime+Step) \cup {None}
TypeOK == /\ now \in 0..MaxTime /\ set \in {"present","deleted"} /\ permit \in BOOLEAN
          /\ rows \in [Principals -> [made : Times, active : Times, asked : Times, removed : Times]]
RefusedWriteFrame == ~permit => (rows=prior /\ set=priorSet)
OutstandingBound == Cardinality(Pending(now)) <= Outstanding
HiddenUntilCreated == \A p \in Principals : Listed(rows[p], now) => now >= rows[p].made + Step
ListedUntilDeleted == \A p \in Principals :
  (Exists(rows[p]) /\ rows[p].asked # None /\ now < rows[p].asked + Step) => Listed(rows[p], now)
DeleteAfterCreate == \A p \in Principals : (Exists(rows[p]) /\ rows[p].asked # None) => rows[p].active <= rows[p].asked
NoAssignmentWithoutSet == set="deleted" => \A p \in Principals : ~Live(rows[p], now)
=============================================================================
