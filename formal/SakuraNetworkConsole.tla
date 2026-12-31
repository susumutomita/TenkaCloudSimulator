------------------------- MODULE SakuraNetworkConsole -------------------------
EXTENDS Naturals

\* One mount per authenticated owner/zone binding. A new selection or
\* refresh advances the turn. A retired request can complete after abort.
VARIABLES mount, turn, page, pending, event
vars == <<mount, turn, page, pending, event>>
Kinds == {"switch","bridge","interface","packetfilter"}
Targets == {"bridge","switch","shared","packetfilter"}
\* Edges are named by destination. The switch owns the bridge edge and
\* the interface owns the others. A shared segment uses the switch slot.
Graphs == {g \in SUBSET Targets : ~({"switch","shared"} \subseteq g)}
Replies == {"saved","refused"}
Task(m,n,k) == [ctx |-> m, rev |-> n, kind |-> k]
Active == {r \in pending : r.ctx = mount /\ r.rev = turn}
Idle == [kind |-> "idle"]

Init ==
    /\ mount = 0 /\ turn = 0 /\ page = "hidden" /\ pending = {} /\ event = Idle

Mount ==
    /\ mount < 2 /\ pending = Active
    /\ mount' = mount + 1 /\ turn' = 0
    /\ \E enabled, owner, zone \in BOOLEAN :
        LET show == enabled /\ owner /\ zone
        IN /\ page' = IF show THEN "loading" ELSE "hidden"
           /\ pending' = IF show THEN pending \cup {Task(mount',0,"read")} ELSE pending
           /\ event' = [kind |-> "mount", enabled |-> enabled, owner |-> owner, zone |-> zone]

Navigate ==
    /\ page # "hidden" /\ turn = 0 /\ pending = Active
    /\ \A r \in Active : r.kind \notin Replies
    /\ turn' = 1 /\ page' = "loading" /\ event' = Idle
    /\ pending' = pending \cup {Task(mount,turn',"read")}
    /\ UNCHANGED mount

\* A read covers a list or one detail and its connection choices.
\* A failed read after a saved change never exposes a resubmittable form.
Project(a,again) ==
    IF a \in {"partial","wrongID","failed"} THEN
        IF again THEN "savedFailed" ELSE "failed"
    ELSE a
Read(r) ==
    /\ r.kind \in {"read","reload"}
    /\ \E a \in {"list","full","detail","partial","wrongID","failed"} :
        LET live == r.ctx = mount /\ r.rev = turn
        IN /\ page' = IF live THEN Project(a,r.kind = "reload") ELSE page
           /\ event' = [kind |-> "read", stale |-> r \notin Active, before |-> page,
                        answer |-> a, again |-> r.kind = "reload"]
    /\ pending' = pending \ {r}
    /\ UNCHANGED <<mount,turn>>

\* Each submission samples one provider transaction. A different client
\* may have changed the connections or rules since the view was loaded.
Submit(ok) ==
    /\ Active = {}
    /\ pending' = pending \cup {Task(mount,turn,IF ok THEN "saved" ELSE "refused")}
    /\ UNCHANGED <<mount,turn,page>>

\* The editor's original expression hash is 1. A competing edit yields 2.
\* Only packet filter PUT carries OriginalExpressionHash.
Save ==
    /\ \E create \in BOOLEAN, k \in Kinds, actual \in 1..2 :
        /\ page = (IF create THEN "list" ELSE "detail")
        /\ LET guarded == ~create /\ k = "packetfilter"
               sent == IF guarded THEN 1 ELSE 0
           IN /\ Submit(sent = 0 \/ sent = actual)
              /\ event' = [kind |-> "save", create |-> create, resource |-> k,
                           sent |-> sent, actual |-> actual, busy |-> Active # {}]

Delete ==
    /\ page = "detail"
    /\ \E k \in Kinds, links \in Graphs, confirmed \in BOOLEAN :
        /\ confirmed
        /\ LET used == k \in links \/ (k = "switch" /\ "bridge" \in links)
               after == IF k = "interface" THEN links \cap {"bridge"} ELSE links
           IN /\ Submit(~used)
              /\ event' = [kind |-> "delete", resource |-> k, confirmed |-> confirmed,
                           before |-> links, after |-> after, busy |-> Active # {}]

\* DELETE names only a target kind. Re-read the link and compare
\* its current target with the selection before disconnecting.
\* An available bridge has no switch in this zone. Only the first
\* interface of a server may be attached to the shared segment.
Link ==
    /\ page = "detail"
    /\ \E k \in {"switch","interface"}, t \in Targets, links \in Graphs, first, free, same \in BOOLEAN :
        /\ IF k = "switch" THEN t = "bridge" ELSE t # "bridge"
        /\ (t \in links => same)
        /\ LET add == t \notin links
               occupied == IF t = "switch" THEN "shared" \in links ELSE t = "shared" /\ "switch" \in links
               ok == ~add \/ (~occupied /\ (t # "shared" \/ first) /\ (t # "bridge" \/ free))
               after == IF ~ok THEN links ELSE IF add THEN links \cup {t} ELSE links \ {t}
           IN /\ Submit(ok)
              /\ event' = [kind |-> "link", resource |-> k, target |-> t, add |-> add,
                           first |-> first, free |-> free, same |-> same,
                           before |-> links, after |-> after, busy |-> Active # {}]

Acknowledge(r) ==
    /\ r.kind \in Replies
    /\ LET current == r.ctx = mount
           rest == pending \ {r}
       IN /\ page' = IF current THEN (IF r.kind = "saved" THEN "saved" ELSE "failed") ELSE page
          /\ pending' = IF current /\ r.kind = "saved" THEN rest \cup {Task(mount,turn,"reload")} ELSE rest
    /\ event' = [kind |-> "ack", stale |-> r \notin Active, before |-> page, prior |-> Active, ok |-> r.kind = "saved"]
    /\ UNCHANGED <<mount,turn>>

Next == Mount \/ Navigate \/ Save \/ Delete \/ Link \/ (\E r \in pending : Read(r) \/ Acknowledge(r))
Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ mount \in 0..2 /\ turn \in 0..1
    /\ page \in {"hidden","loading","list","full","detail","saved","failed","savedFailed"}
    /\ pending \subseteq [ctx : 1..2, rev : 0..1, kind : Replies \cup {"read","reload"}]
Discovery == event.kind = "mount" => (page = "loading") = (event.enabled /\ event.owner /\ event.zone)
CurrentRead == event.kind = "read" => (event.stale => page = event.before)
Projection == event.kind = "read" => (~event.stale =>
    IF event.answer \in {"list","full","detail"} THEN page = event.answer
    ELSE page = IF event.again THEN "savedFailed" ELSE "failed")
SingleAction == event.kind \in {"save","delete","link"} => ~event.busy
Accepted == Task(mount,turn,"saved") \in Active
Editor == event.kind = "save" =>
    /\ page = (IF event.create THEN "list" ELSE "detail")
    /\ IF event.resource = "packetfilter" /\ ~event.create
       THEN event.sent = 1 /\ (Accepted = (event.actual = 1))
       ELSE event.sent = 0 /\ Accepted
ConfirmedDelete == event.kind = "delete" =>
    /\ page = "detail" /\ event.confirmed
    /\ Accepted = (event.resource \notin event.before /\ (event.resource # "switch" \/ "bridge" \notin event.before))
    /\ event.after = IF event.resource = "interface" THEN event.before \ {"switch","shared","packetfilter"} ELSE event.before
Pair == event.kind = "link" =>
    (event.resource = "switch" /\ event.target = "bridge") \/
    (event.resource = "interface" /\ event.target \in {"switch","shared","packetfilter"})
Connection == event.kind = "link" =>
    LET g == event.before
        t == event.target
        allowed == (g \cup {t}) \in Graphs /\ (t # "bridge" \/ event.free) /\ (t # "shared" \/ event.first)
    IN /\ (event.add \/ event.same)
       /\ Accepted = (t \in g \/ allowed)
       /\ event.after = IF ~Accepted THEN g ELSE IF t \in g THEN g \ {t} ELSE g \cup {t}
CurrentWrite == event.kind = "ack" => (event.stale => page = event.before /\ Active = event.prior)
Readback == event.kind = "ack" => (~event.stale =>
    IF event.ok THEN page = "saved" /\ Active = {Task(mount,turn,"reload")}
    ELSE page = "failed" /\ Active = {})
====
