---------------------- MODULE FirehoseS3Delivery ----------------------
EXTENDS Naturals, Sequences

Owners == {"A","B"}
Peer(o) == IF o = "A" THEN "B" ELSE "A"
Original(o) == IF o="A" THEN 1 ELSE 4
Batch(o) == IF o="A" THEN <<2,3>> ELSE <<5,6>>
Initial(o) == [queue |-> <<Original(o)>>, objects |-> << <<Original(o)>> >>, live |-> TRUE]
Frame == [o \in Owners |-> Initial(o)]
Conditions == {"ok","producerDeny","legacy","untrusted","wrongRegion","newRole","newBucket","s3Deny","passDeny"}
Events == {"timer","size","immediate","early","restart","revoke","replaceRole",
           "replaceBucket","failS3","cancel","expire","partialExpiry","delete","producerRetry"}
VARIABLES stage, owner, condition, event, ledger, ack, before, attempt, reason
vars == <<stage,owner,condition,event,ledger,ack,before,attempt,reason>>

Init == /\ stage="setup" /\ owner \in Owners /\ condition \in Conditions
        /\ event="early" /\ ledger=Frame /\ ack=FALSE /\ before=Frame
        /\ attempt=FALSE /\ reason="normal"
Verified == condition \notin {"legacy","untrusted","wrongRegion","passDeny"}
OwnsDestination == condition \notin {"newRole","newBucket","s3Deny"}
MayAppend == Verified /\ OwnsDestination /\ condition # "producerDeny"
Produce == /\ stage="setup" /\ stage'="buffered"
           /\ ack'=MayAppend
           /\ ledger'=IF MayAppend THEN [ledger EXCEPT ![owner].queue = @ \o Batch(owner)] ELSE ledger
           /\ UNCHANGED <<owner,condition,event,before,attempt,reason>>
Arrange == /\ stage="buffered" /\ stage'="flush"
           /\ event' \in Events
           /\ before'=ledger
           /\ UNCHANGED <<owner,condition,ledger,ack,attempt,reason>>

Due == event \in {"size","timer","immediate","failS3","cancel","replaceRole","replaceBucket","revoke"}
Authorized == event \notin {"revoke","replaceRole","replaceBucket"}
Durable == event \notin {"failS3","cancel"}
Publish(s) == [s EXCEPT !.objects=Append(@,s.queue), !.queue= <<>>]
FirstFlush ==
    /\ stage="flush" /\ stage'="retry"
    /\ attempt'=Due /\ reason'=event
    /\ ledger'= CASE event="delete" -> [ledger EXCEPT ![owner].live=FALSE, ![owner].queue= <<>>]
                  [] event="expire" -> [ledger EXCEPT ![owner].queue= <<>>]
                  [] event="partialExpiry" -> [ledger EXCEPT ![owner].queue=Tail(@)]
                  [] event="producerRetry" /\ ack -> [ledger EXCEPT ![owner].queue=@ \o Batch(owner)]
                  [] Due /\ Authorized /\ Durable -> [ledger EXCEPT ![owner]=Publish(@)]
                  [] OTHER -> ledger
    /\ UNCHANGED <<owner,condition,event,ack,before>>

\* A new attempt can recover a transient write, cancellation or revoked
\* policy. A replaced role or bucket never acquires the earlier generation.
TryAgain == /\ stage="retry" /\ stage'="done"
            /\ ledger'=IF reason \in {"failS3","cancel","revoke","restart"}
                         THEN [ledger EXCEPT ![owner]=Publish(@)] ELSE ledger
            /\ UNCHANGED <<owner,condition,event,ack,before,attempt,reason>>
PeerSend == /\ stage="done" /\ stage'="peer"
            /\ ledger'=[ledger EXCEPT ![Peer(owner)]=Publish(@)]
            /\ UNCHANGED <<owner,condition,event,ack,before,attempt,reason>>
Next == Produce \/ Arrange \/ FirstFlush \/ TryAgain \/ PeerSend
Spec == Init /\ [][Next]_vars

TypeOK == /\ owner \in Owners /\ stage \in {"setup","buffered","flush","retry","done","peer"}
          /\ ack \in BOOLEAN /\ attempt \in BOOLEAN
          /\ \A o \in Owners : ledger[o].queue \in Seq(1..6) /\ ledger[o].live \in BOOLEAN
ExpectedQueue == IF condition="ok" THEN <<Original(owner)>> \o Batch(owner) ELSE <<Original(owner)>>
Admission == stage#"setup" => (ack=(condition="ok"))
BufferedOrder == stage \in {"buffered","flush"} => ledger[owner].queue=ExpectedQueue /\ ledger[owner].objects=Frame[owner].objects
PeerIsolation == IF stage="peer" THEN ledger[Peer(owner)]=Publish(Initial(Peer(owner))) ELSE ledger[Peer(owner)]=Initial(Peer(owner))
AfterFirst == stage="retry"
FirstVisible == AfterFirst /\ event \in {"size","timer","immediate"} =>
               ledger[owner].queue= <<>> /\ ledger[owner].objects=Append(Frame[owner].objects,ExpectedQueue)
FailureFrame == AfterFirst /\ event \in {"early","restart","revoke","replaceRole","replaceBucket","failS3","cancel"} =>
                ledger=before
Finish == stage \in {"done","peer"}
ExactInternalRetry == Finish /\ reason \in {"size","timer","immediate","failS3","cancel","revoke","restart"} =>
                      ledger[owner].objects=Append(Frame[owner].objects,ExpectedQueue) /\ ledger[owner].queue= <<>>
GenerationBound == Finish /\ reason \in {"replaceRole","replaceBucket","early"} =>
                   ledger[owner]=before[owner]
ProducerReplay == stage \in {"retry","done","peer"} /\ event="producerRetry" =>
                  ledger[owner].objects=Frame[owner].objects /\ ledger[owner].queue=(IF ack THEN ExpectedQueue \o Batch(owner) ELSE ExpectedQueue)
Retirement == stage \in {"retry","done","peer"} /\ event \in {"delete","expire"} =>
              ledger[owner].queue= <<>> /\ ledger[owner].objects=before[owner].objects /\ ledger[owner].live=(event#"delete")
MixedRetention == stage \in {"retry","done","peer"} /\ event="partialExpiry" =>
                  ledger[owner].queue=Tail(ExpectedQueue) /\ ledger[owner].objects=before[owner].objects
=======================================================================
