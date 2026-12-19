---- MODULE PushLocalSink ----
\* AWS End User Messaging Push: projects, one push channel per project and
\* the bounded local delivery records of SendMessages in two Regions. A
\* refused request (denied, invalid or for a missing project) changes nothing;
\* a request in one Region touches only that Region's project.
EXTENDS Naturals, Sequences

Regions == {"r1", "r2"}
Cap == 2
Channels == {"none", "disabled", "enabled"}
Statuses == {"SUCCESSFUL", "PERMANENT_FAILURE"}
Records == [status: Statuses, enabledAtSend: BOOLEAN]
Ops == {"init", "create", "delete", "channel", "send"}

VARIABLES exists, channel, records, last
vars == <<exists, channel, records, last>>
state == <<exists, channel, records>>

\* At most Cap records; the newest are kept.
Keep(s) == IF Len(s) > Cap THEN SubSeq(s, Len(s) - Cap + 1, Len(s)) ELSE s

Touched == {x \in Regions : exists'[x] # exists[x] \/ channel'[x] # channel[x] \/ records'[x] # records[x]}

Init == /\ exists = [r \in Regions |-> FALSE]
        /\ channel = [r \in Regions |-> "none"]
        /\ records = [r \in Regions |-> <<>>]
        /\ last = [op |-> "init", region |-> "r1", accepted |-> TRUE, changed |-> {}]

\* accepted restates the refusal conditions from the request alone, so a
\* handler that drops a guard is observed by RefusedChangesNothing.
Done(op, r, accepted) == last' = [op |-> op, region |-> r, accepted |-> accepted, changed |-> Touched]

CreateApp(r) == /\ ~exists[r]
                /\ exists' = [exists EXCEPT ![r] = TRUE]
                /\ UNCHANGED <<channel, records>>
                /\ Done("create", r, TRUE)

\* Channels and records reference the project and go with it.
DeleteApp(r) == /\ exists[r]
                /\ exists' = [exists EXCEPT ![r] = FALSE]
                /\ channel' = [channel EXCEPT ![r] = "none"]
                /\ records' = [records EXCEPT ![r] = <<>>]
                /\ Done("delete", r, TRUE)

UpdateChannel(r, enabled, allowed) ==
    LET ok == allowed /\ exists[r] IN
    /\ IF ok THEN channel' = [channel EXCEPT ![r] = IF enabled THEN "enabled" ELSE "disabled"]
             ELSE UNCHANGED channel
    /\ UNCHANGED <<exists, records>>
    /\ Done("channel", r, allowed /\ exists[r])

DeleteChannel(r, allowed) ==
    LET ok == allowed /\ exists[r] /\ channel[r] # "none" IN
    /\ IF ok THEN channel' = [channel EXCEPT ![r] = "none"] ELSE UNCHANGED channel
    /\ UNCHANGED <<exists, records>>
    /\ Done("channel", r, allowed /\ exists[r] /\ channel[r] # "none")

\* One address per send: delivered to the local sink only when the channel
\* is enabled, otherwise a permanent failure. Both are recorded.
Send(r, allowed, valid) ==
    LET ok == allowed /\ valid /\ exists[r]
        rec == [status |-> IF channel[r] = "enabled" THEN "SUCCESSFUL" ELSE "PERMANENT_FAILURE",
                enabledAtSend |-> channel[r] = "enabled"] IN
    /\ IF ok THEN records' = [records EXCEPT ![r] = Keep(Append(@, rec))] ELSE UNCHANGED records
    /\ UNCHANGED <<exists, channel>>
    /\ Done("send", r, allowed /\ valid /\ exists[r])

Next == \E r \in Regions, a \in BOOLEAN, v \in BOOLEAN :
          \/ CreateApp(r) \/ DeleteApp(r)
          \/ UpdateChannel(r, v, a) \/ DeleteChannel(r, a)
          \/ Send(r, a, v)

TypeOK == /\ exists \in [Regions -> BOOLEAN]
          /\ channel \in [Regions -> Channels]
          /\ \A r \in Regions : records[r] \in Seq(Records)
          /\ last.op \in Ops /\ last.region \in Regions /\ last.accepted \in BOOLEAN /\ last.changed \subseteq Regions

\* SUCCESSFUL only for an address whose channel was enabled when it was sent.
SuccessOnlyWhenEnabled == \A r \in Regions : \A i \in 1..Len(records[r]) :
    records[r][i].status = "SUCCESSFUL" <=> records[r][i].enabledAtSend

RecordsBounded == \A r \in Regions : Len(records[r]) <= Cap

NoOrphans == \A r \in Regions : ~exists[r] => channel[r] = "none" /\ records[r] = <<>>

RefusedChangesNothing == ~last.accepted => last.changed = {}

RegionIsolation == last.changed \subseteq {last.region}
====
