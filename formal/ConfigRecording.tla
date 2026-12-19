--------------------------- MODULE ConfigRecording ---------------------------
EXTENDS Naturals, Sequences
CONSTANTS MaxGen, Limit
VARIABLES res, recording, tracked, items, rule, eval, prior, permit, leaked, fresh
vars == <<res,recording,tracked,items,rule,eval,prior,permit,leaked,fresh>>
LiveTags == {"untagged","tagged"}
Statuses == {"ResourceDiscovered","OK","ResourceDeleted"}
Kinds == {"start","stop","read","putRule","deleteRule","reevaluate"}
PassKinds == {"start","stop","read","putRule"}
Live(t) == t.tag \in LiveTags
Snapshot == [recording |-> recording, tracked |-> tracked, items |-> items, rule |-> rule, eval |-> eval]
Init == /\ res=[gen |-> 0, tag |-> "absent"] /\ recording=FALSE
        /\ tracked=[gen |-> 0, tag |-> "none"] /\ items= <<>> /\ rule=FALSE /\ eval="none"
        /\ prior=[recording |-> FALSE, tracked |-> [gen |-> 0, tag |-> "none"], items |-> <<>>, rule |-> FALSE, eval |-> "none"]
        /\ permit=TRUE /\ leaked=FALSE /\ fresh=TRUE

\* The owning service changes its resource; AWS Config is not involved.
Create(tag) == /\ res.tag="absent" /\ res.gen < MaxGen /\ res'=[gen |-> res.gen+1, tag |-> tag]
Retag == /\ Live(res) /\ res'=[res EXCEPT !.tag=IF res.tag="tagged" THEN "untagged" ELSE "tagged"]
Delete == /\ Live(res) /\ res'=[res EXCEPT !.tag="absent"]
World == /\ ((\E tag \in LiveTags : Create(tag)) \/ Retag \/ Delete)
         /\ fresh'=FALSE /\ UNCHANGED <<recording,tracked,items,rule,eval,prior,permit,leaked>>

\* One recording pass: the new tracked state and the statuses it appends.
Seen == [gen |-> res.gen, tag |-> res.tag]
Capture == CASE res.tag="absent" -> IF Live(tracked) THEN <<[tracked EXCEPT !.tag="deleted"], <<"ResourceDeleted">> >>
                                                         ELSE <<tracked, <<>> >>
             [] ~Live(tracked) -> <<Seen, <<"ResourceDiscovered">> >>
             [] tracked.gen # res.gen -> <<Seen, <<"ResourceDeleted","ResourceDiscovered">> >>
             [] tracked.tag # res.tag -> <<Seen, <<"OK">> >>
             [] OTHER -> <<tracked, <<>> >>
Keep(s,live) == LET cap == IF live THEN Limit+1 ELSE Limit
                IN IF Len(s) > cap THEN SubSeq(s, Len(s)-cap+1, Len(s)) ELSE s
Verdict(t,r) == IF r /\ Live(t) THEN (IF t.tag="tagged" THEN "COMPLIANT" ELSE "NON_COMPLIANT") ELSE "none"

Request(k,allowed,durable) ==
  LET ok == allowed /\ durable
      running == k="start" \/ recording
      doPass == k \in PassKinds /\ running
      pass == IF doPass THEN Capture ELSE <<tracked, <<>> >>
      nextRule == IF k="putRule" THEN TRUE ELSE IF k="deleteRule" THEN FALSE ELSE rule
  IN /\ (k="reevaluate" => rule)
     /\ prior'=Snapshot /\ permit'=(allowed /\ durable)
     /\ IF ok
        THEN /\ recording'=IF k="start" THEN TRUE ELSE IF k="stop" THEN FALSE ELSE recording
             /\ tracked'=pass[1]
             /\ items'=Keep(items \o pass[2], Live(pass[1]))
             /\ rule'=nextRule
             /\ eval'=IF k="deleteRule" THEN "none" ELSE Verdict(pass[1], nextRule)
             /\ leaked'=(leaked \/ (pass[2] # <<>> /\ ~running))
             /\ fresh'=(fresh \/ doPass)
        ELSE UNCHANGED <<recording,tracked,items,rule,eval,leaked,fresh>>
     /\ UNCHANGED res
Next == World \/ (\E k \in Kinds, a,d \in BOOLEAN : Request(k,a,d)) \/ UNCHANGED vars

TypeOK == /\ res.gen \in 0..MaxGen /\ res.tag \in LiveTags \cup {"absent"}
          /\ tracked.gen \in 0..MaxGen /\ tracked.tag \in LiveTags \cup {"none","deleted"}
          /\ recording \in BOOLEAN /\ rule \in BOOLEAN /\ permit \in BOOLEAN /\ leaked \in BOOLEAN /\ fresh \in BOOLEAN
          /\ eval \in {"none","COMPLIANT","NON_COMPLIANT"}
          /\ \A i \in 1..Len(items) : items[i] \in Statuses
StoppedRecorderWritesNothing == ~leaked
RefusedRequestChangesNothing == ~permit => Snapshot=prior
PassRecordsCurrentState == fresh => IF res.tag="absent" THEN ~Live(tracked) ELSE tracked=[gen |-> res.gen, tag |-> res.tag]
EvaluationFollowsRecordedState ==
  eval = IF rule /\ tracked.tag="tagged" THEN "COMPLIANT"
         ELSE IF rule /\ tracked.tag="untagged" THEN "NON_COMPLIANT" ELSE "none"
HistoryIsOrdered == \A i \in 2..Len(items) :
  /\ items[i]="OK" => items[i-1] # "ResourceDeleted"
  /\ items[i]="ResourceDiscovered" => items[i-1]="ResourceDeleted"
  /\ items[i]="ResourceDeleted" => items[i-1] # "ResourceDeleted"
HistoryIsBounded == /\ Len(items) <= Limit+1
                    /\ tracked.tag="deleted" => Len(items) <= Limit
                    /\ Live(tracked) => (Len(items) >= 1 /\ items[Len(items)] # "ResourceDeleted")
=============================================================================
