--------------------- MODULE ControlTowerEnabledControls ---------------------
(* Enabled controls of AWS Control Tower in the simulator: a control of the
   operator's catalog enabled on a live OU of the native organization, at most
   once per Region, control and target; disabled only in its own Region; a
   per-Region limit; operations visible for the retention period. *)
EXTENDS Naturals, FiniteSets
VARIABLES clock, n, enabled, ops
vars == <<clock, n, enabled, ops>>
Regions == {"r1", "r2"}
Catalog == {"c1", "c2"}
Controls == Catalog \cup {"ghost"}
Units == {"u1", "u2"}
Targets == Units \cup {"gone"}
MaxEnabled == 2
Retention == 1
MaxSteps == 3
Init == clock = 0 /\ n = 0 /\ enabled = {} /\ ops = {}

Live(r) == {e \in enabled : e.reg = r}
Record(kind, r, e) == [id |-> n + 1, kind |-> kind, reg |-> r, ctlReg |-> e.reg, at |-> clock]

Enable(r, c, u) ==
  /\ n < MaxSteps
  /\ c \in Catalog
  /\ u \in Units
  /\ ~\E e \in enabled : e.reg = r /\ e.ctl = c /\ e.tgt = u
  /\ Cardinality(Live(r)) < MaxEnabled
  /\ LET e == [id |-> n + 1, reg |-> r, ctl |-> c, tgt |-> u] IN
       /\ enabled' = enabled \cup {e}
       /\ ops' = ops \cup {Record("ENABLE", r, e)}
  /\ n' = n + 1
  /\ UNCHANGED clock

Disable(r, id) ==
  /\ n < MaxSteps
  /\ \E e \in enabled :
       /\ e.id = id
       /\ e.reg = r
       /\ enabled' = enabled \ {e}
       /\ ops' = ops \cup {Record("DISABLE", r, e)}
  /\ n' = n + 1
  /\ UNCHANGED clock

Tick == clock < 3 /\ clock' = clock + 1 /\ UNCHANGED <<n, enabled, ops>>

\* An operation is reported while it is inside the retention period.
Visible(r) == {o \in ops : o.reg = r /\ clock <= o.at + Retention}

Next == Tick
  \/ (\E r \in Regions, c \in Controls, u \in Targets : Enable(r, c, u))
  \/ (\E r \in Regions, id \in 1..MaxSteps : Disable(r, id))
  \/ UNCHANGED vars

TypeOK == /\ clock \in 0..3 /\ n \in 0..MaxSteps
          /\ \A e \in enabled : e.reg \in Regions /\ e.ctl \in Controls /\ e.tgt \in Targets
OnlyCatalogControls == \A e \in enabled : e.ctl \in Catalog
OnlyLiveUnits == \A e \in enabled : e.tgt \in Units
OnePerPair == \A e, f \in enabled : (e.reg = f.reg /\ e.ctl = f.ctl /\ e.tgt = f.tgt) => e = f
RegionIsolation == \A o \in ops : o.reg = o.ctlReg
EnabledLimit == \A r \in Regions : Cardinality(Live(r)) <= MaxEnabled
OperationRetention == \A r \in Regions : \A o \in Visible(r) : clock <= o.at + Retention
=============================================================================
