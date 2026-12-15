---------------------- MODULE ManagedPrometheusWorkspace ----------------------
\* One workspace, its alert manager definition and the samples of one series.
\* Time is 0..3; samples older than MaxAge or behind the newest sample by more
\* than Window are refused, and a refused call changes nothing.
EXTENDS Naturals, FiniteSets
CONSTANTS MaxAge, Window, Horizon
VARIABLES ws, def, samples, now, last
vars == <<ws, def, samples, now, last>>
Times == 0..Horizon
Newest(s) == IF s = {} THEN 0 ELSE CHOOSE t \in s : \A u \in s : u <= t
None == [op |-> "none", ok |-> FALSE, allowed |-> FALSE, ts |-> 0, newest |-> 0, clock |-> 0,
         ws |-> TRUE, def |-> "none", samples |-> {}]
Record(op, ok, allowed, ts) ==
  last' = [op |-> op, ok |-> ok, allowed |-> allowed, ts |-> ts, newest |-> Newest(samples), clock |-> now,
           ws |-> ws, def |-> def, samples |-> samples]

Init == ws = TRUE /\ def = "none" /\ samples = {} /\ now = 0 /\ last = None

Write(ts, allowed) ==
  LET ok == ws /\ allowed /\ ts + MaxAge >= now /\ (samples = {} \/ ts + Window >= Newest(samples))
  IN /\ samples' = IF ok THEN samples \cup {ts} ELSE samples
     /\ Record("write", ok, allowed, ts)
     /\ UNCHANGED <<ws, def, now>>

Definition(op, allowed, valid) ==
  LET ok == ws /\ allowed /\ valid /\ CASE op = "create" -> def = "none"
                                      [] OTHER -> def # "none"
      next == CASE op = "create" -> "v1" [] op = "put" -> "v2" [] OTHER -> "none"
  IN /\ def' = IF ok THEN next ELSE def
     /\ Record(op, ok, allowed, 0)
     /\ UNCHANGED <<ws, samples, now>>

DeleteWorkspace(allowed) ==
  LET ok == ws /\ allowed
  IN /\ ws' = IF ok THEN FALSE ELSE ws
     /\ def' = IF ok THEN "none" ELSE def
     /\ samples' = IF ok THEN {} ELSE samples
     /\ Record("deleteWorkspace", ok, allowed, 0)
     /\ UNCHANGED now

Tick == now < Horizon /\ now' = now + 1 /\ UNCHANGED <<ws, def, samples, last>>

Next == \/ \E t \in Times, a \in BOOLEAN : Write(t, a)
        \/ \E o \in {"create", "put", "delete"}, a, v \in BOOLEAN : Definition(o, a, v)
        \/ \E a \in BOOLEAN : DeleteWorkspace(a)
        \/ Tick

TypeOK == /\ ws \in BOOLEAN /\ def \in {"none", "v1", "v2"} /\ samples \subseteq Times /\ now \in Times
RefusedChangesNothing == ~last.ok => (ws = last.ws /\ def = last.def /\ samples = last.samples)
AuthorizedChanges == last.ok => last.allowed
NoOrphans == ~ws => (def = "none" /\ samples = {})
SampleWindow == (last.op = "write" /\ last.ok) =>
                  /\ last.ts + MaxAge >= last.clock
                  /\ (last.samples = {} \/ last.ts + Window >= last.newest)
DefinitionExclusive == /\ (last.op = "create" /\ last.ok) => last.def = "none"
                       /\ (last.op \in {"put", "delete"} /\ last.ok) => last.def # "none"
=============================================================================
