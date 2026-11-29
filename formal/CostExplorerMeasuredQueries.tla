------------------ MODULE CostExplorerMeasuredQueries ------------------
EXTENDS Naturals, Sequences

Pending == 90
Unavailable == 91
Refused == 92
Owners == {"a", "b"}
Peer(o) == IF o = "a" THEN "b" ELSE "a"
Samples == [bytes : 1..6, rate : 1..3, tagged : BOOLEAN]
First(o) == [bytes |-> IF o = "a" THEN 2 ELSE 3, rate |-> 1, tagged |-> TRUE]
Second(o) == [bytes |-> IF o = "a" THEN 4 ELSE 5, rate |-> 2, tagged |-> FALSE]
Initial == [o \in Owners |-> <<First(o)>>]
Operations == {"daily","past","forecast","tags","tagForecast","page"}
Conditions == {"ok","ceDeny","foreignView","listDeny","tagDeny",
               "cursorPrincipal","cursorQuery","cursorSamples"}
VARIABLES stage, owner, delivery, ledger, query, condition, before, reply
vars == <<stage, owner, delivery, ledger, query, condition, before, reply>>

Init == /\ stage = "capture"
        /\ owner \in Owners
        /\ delivery \in {"commit","denied","rollback","cancel","invalidStoredTags"}
        /\ ledger = Initial
        /\ before = Initial
        /\ query = "daily" /\ condition = "ok" /\ reply = Pending

Capture == /\ stage = "capture"
           /\ stage' = "restart"
           /\ ledger' = IF delivery = "commit"
                         THEN [ledger EXCEPT ![owner] = Append(@,Second(owner))]
                         ELSE ledger
           /\ UNCHANGED <<owner,delivery,query,condition,before,reply>>

Restart == /\ stage = "restart" /\ stage' = "ready"
           /\ ledger' = ledger
           /\ UNCHANGED <<owner,delivery,query,condition,before,reply>>

Prepare == /\ stage = "ready" /\ stage' = "read"
           /\ query' \in Operations /\ condition' \in Conditions
           /\ before' = ledger
           /\ UNCHANGED <<owner,delivery,ledger,reply>>

TagRead == query \in {"tags","tagForecast"}
CanView == condition # "foreignView"
CanRead == condition # "ceDeny" /\ condition # "listDeny"
CanTag == ~TagRead \/ condition # "tagDeny"
CanPage == query # "page" \/ condition \notin {"cursorPrincipal","cursorQuery","cursorSamples"}
Cost(s) == IF query = "tagForecast" /\ ~s.tagged THEN 0 ELSE s.bytes * s.rate

\* All reports model the currently selected owner. Forecasts return twice the
\* daily mean so a half-unit remains exact with natural number arithmetic.
Report(rows) ==
    LET last == rows[Len(rows)] IN
    CASE query = "past" -> Unavailable
      [] query \in {"forecast","tagForecast"} ->
           IF Len(rows) < 2 THEN Unavailable ELSE Cost(rows[1]) + Cost(last)
      [] query = "tags" -> IF last.tagged THEN 1 ELSE 0
      [] OTHER -> Cost(last)
Read == /\ stage = "read" /\ stage' = "done"
        /\ reply' = IF CanView /\ CanRead /\ CanTag /\ CanPage
                    THEN Report(ledger[owner]) ELSE Refused
        /\ ledger' = before
        /\ UNCHANGED <<owner,delivery,query,condition,before>>
Next == Capture \/ Restart \/ Prepare \/ Read
Spec == Init /\ [][Next]_vars

TypeOK == /\ owner \in Owners /\ stage \in {"capture","restart","ready","read","done"}
          /\ \A o \in Owners : ledger[o] \in Seq(Samples) /\ Len(ledger[o]) \in 1..3
          /\ reply \in {Pending,Unavailable,Refused} \cup (0..60)
Published(o) == IF delivery = "commit" /\ o = owner
                THEN <<First(o),Second(o)>> ELSE <<First(o)>>
CaptureAtomic == stage \in {"restart","ready","read"} => ledger[owner] = Published(owner)
PeerIsolation == ledger[Peer(owner)] = Initial[Peer(owner)]
ReadFrame == stage = "done" => ledger = before
Prohibited == condition \in {"ceDeny","listDeny","foreignView"}
              \/ (query \in {"tags","tagForecast"} /\ condition = "tagDeny")
              \/ (query = "page" /\ condition \in {"cursorPrincipal","cursorQuery","cursorSamples"})
Admission == stage = "done" => ((reply = Refused) = Prohibited)
Successful == stage = "done" /\ ~Prohibited
Latest(o) == IF delivery = "commit" THEN Second(o) ELSE First(o)
MissingDay == Successful /\ query = "past" => reply = Unavailable
DailyValue == Successful /\ query \in {"daily","page"} =>
              reply = Latest(owner).bytes * Latest(owner).rate
TagValue == Successful /\ query = "tags" => reply = IF delivery = "commit" THEN 0 ELSE 1
ForecastValue == Successful /\ query \in {"forecast","tagForecast"} =>
    reply = IF delivery # "commit" THEN Unavailable
            ELSE First(owner).bytes * First(owner).rate +
                 (IF query = "tagForecast" THEN 0 ELSE Second(owner).bytes * Second(owner).rate)
=======================================================================
