------------------------ MODULE KinesisStreamRecords -------------------------
EXTENDS Naturals, Sequences
CONSTANT None
VARIABLES trial, s
Shards == {0,1}
Entry(id, shard, data) == [seq |-> id, shard |-> shard, data |-> data]
Stored == <<Entry(1,0,"first"), Entry(2,1,"other"), Entry(3,0,"last")>>
EmptyWrite == [rows |-> <<>>, next |-> 1, seen |-> None]
EmptyRead == [epoch |-> 1, token |-> None, expired |-> FALSE, reopened |-> FALSE, reopenFrame |-> None, seen |-> None]
EmptyTime == [present |-> TRUE, period |-> 2, age |-> 0, retired |-> FALSE, seen |-> None]
EmptyView == [scope |-> 1, job |-> 0, displayed |-> 0]
Init == \/ /\ trial="write" /\ s=EmptyWrite
        \/ /\ trial="read" /\ s=EmptyRead
        \/ /\ trial="time" /\ s=EmptyTime
        \/ /\ trial="view" /\ s=EmptyView

\* A simulated batch contains two distinguishable bytestrings with independent
\* shard placement. A full budget creates a per-entry failure; a SQLite failure
\* rolls back the complete batch, including its otherwise admissible prefix.
Write(shard, width, authorized, commit) ==
 LET room == 2-Len(s.rows)
     count == IF width<room THEN width ELSE room
     accepted == IF authorized /\ commit THEN count ELSE 0
     rows == [i \in 1..accepted |-> Entry(s.next+i-1,IF i=1 THEN shard ELSE 1-shard,
                                          IF i=1 THEN "first" ELSE "other")]
     outcome == [prior |-> s.rows, base |-> s.next, selected |-> shard, width |-> width,
                 ok |-> authorized /\ commit, ack |-> accepted]
 IN s'=[s EXCEPT !.rows=@ \o rows, !.next=@+accepted, !.seen=outcome]
WriteSteps == \E shard \in Shards, width \in {1,2}, a \in BOOLEAN,c \in BOOLEAN : Write(shard,width,a,c)

\* The fixed fixture has a record in a second shard between two records in the
\* first shard. Position is the exclusive sequence carried by a real iterator.
Open(shard, after) == s'=[s EXCEPT !.token=[epoch |-> s.epoch, shard |-> shard, after |-> after],
                                  !.expired=FALSE, !.reopenFrame=None, !.seen=None]
Read(auth, owner, region) ==
 /\ s.token # None
 /\ LET c == s.token
        eligible == auth /\ owner /\ region /\ c.epoch=s.epoch /\ ~s.expired
        hits == {i \in 1..Len(Stored) : s.epoch=1 /\ Stored[i].shard=c.shard /\ i>c.after}
        picked == IF eligible /\ hits#{} THEN CHOOSE i \in hits : \A j \in hits : i<=j ELSE 0
        reply == [token |-> c, preExpired |-> s.expired, auth |-> auth, owner |-> owner, region |-> region,
                  success |-> eligible, id |-> picked, data |-> IF picked=0 THEN "none" ELSE Stored[picked].data]
    IN s'=[s EXCEPT !.seen=reply, !.reopenFrame=None,
              !.token=IF eligible /\ picked#0 THEN [c EXCEPT !.after=picked] ELSE c]
ReadSteps == \/ \E h \in Shards, p \in 0..3 : Open(h,p)
             \/ \E a \in BOOLEAN,o \in BOOLEAN,r \in BOOLEAN : Read(a,o,r)
             \/ /\ s.token#None /\ ~s.expired /\ s'=[s EXCEPT !.expired=TRUE, !.reopenFrame=None, !.seen=None]
             \/ /\ s.epoch=1 /\ s'=[s EXCEPT !.epoch=2, !.reopenFrame=None, !.seen=None]
             \/ /\ ~s.reopened /\ s'=[s EXCEPT !.reopened=TRUE, !.reopenFrame=[token |-> s.token, epoch |-> s.epoch, expired |-> s.expired], !.seen=None]

\* Age advances without a background mutation; a later read or retention
\* change removes expired data. An extension must check the old deadline too.
Tick == /\ s.age<2 /\ s'=[s EXCEPT !.age=@+1, !.seen=None]
Change(period,commit) ==
 LET keep == s.present /\ s.age<s.period /\ s.age<period
     w == [prior |-> s.present, old |-> s.period, new |-> period, commit |-> commit]
 IN s'=[s EXCEPT !.period=IF commit THEN period ELSE s.period,
          !.present=IF commit THEN keep ELSE s.present,
          !.retired=s.retired \/ (commit /\ ~keep), !.seen=w]
TimeSteps == Tick \/ \E p \in {1,2}, c \in BOOLEAN : Change(p,c)

\* A scoped record read can complete after its stream detail unmounts. A new
\* mounted detail starts with no result; completion only publishes to its owner.
ViewSteps == \/ /\ s.job=0 /\ s'=[s EXCEPT !.job=s.scope]
             \/ /\ s.scope=1 /\ s'=[s EXCEPT !.scope=2, !.displayed=0]
             \/ /\ s.job#0 /\ s'=[s EXCEPT !.displayed=IF s.job=s.scope THEN s.job ELSE s.displayed, !.job=0]
Next == /\ UNCHANGED trial
        /\ CASE trial="write"->WriteSteps [] trial="read"->ReadSteps [] trial="time"->TimeSteps [] OTHER->ViewSteps

TypeOK == CASE trial="write" -> Len(s.rows)<=2 /\ s.next \in 1..3
          [] trial="read" -> s.epoch \in {1,2} /\ s.expired \in BOOLEAN
          [] trial="time" -> s.age \in 0..2 /\ s.period \in {1,2} /\ s.present \in BOOLEAN
          [] trial="view" -> s.scope \in {1,2} /\ s.job \in 0..2 /\ s.displayed \in 0..2
          [] OTHER -> FALSE
BatchAgreement == IF trial#"write" THEN TRUE ELSE IF s.seen=None THEN TRUE ELSE
 LET w==s.seen
     n==IF ~w.ok THEN 0 ELSE IF Len(w.prior)+w.width<=2 THEN w.width ELSE 2-Len(w.prior)
 IN /\ w.ack=n /\ Len(s.rows)=Len(w.prior)+n /\ s.next=w.base+n
    /\ \A i \in 1..Len(w.prior): s.rows[i]=w.prior[i]
    /\ \A j \in 1..n: s.rows[Len(w.prior)+j]=Entry(w.base+j-1,IF j=1 THEN w.selected ELSE 1-w.selected,
                                               IF j=1 THEN "first" ELSE "other")
IteratorAgreement == IF trial#"read" THEN TRUE ELSE IF s.seen=None THEN TRUE ELSE
 LET w==s.seen
     c==w.token
     can==w.auth /\ w.owner /\ w.region /\ ~w.preExpired /\ c.epoch=s.epoch
     expected==IF ~can \/ s.epoch#1 THEN 0 ELSE
               IF c.shard=1 THEN (IF c.after<2 THEN 2 ELSE 0)
               ELSE IF c.after<1 THEN 1 ELSE IF c.after<3 THEN 3 ELSE 0
 IN /\ w.success=can /\ w.id=expected
    /\ w.data=CASE expected=0->"none" [] expected=1->"first" [] expected=2->"other" [] OTHER->"last"
    /\ s.token.after=IF expected=0 THEN c.after ELSE expected
RestartKeepsPosition == IF trial#"read" THEN TRUE ELSE IF s.reopenFrame=None THEN TRUE ELSE
 /\ s.token=s.reopenFrame.token /\ s.epoch=s.reopenFrame.epoch /\ s.expired=s.reopenFrame.expired
RetentionAgreement == IF trial#"time" THEN TRUE ELSE IF s.seen=None THEN TRUE ELSE
 LET w==s.seen
 IN /\ s.period=IF w.commit THEN w.new ELSE w.old
    /\ s.present=IF w.commit THEN (w.prior /\ s.age<w.old /\ s.age<w.new) ELSE w.prior
    /\ (s.retired => ~s.present)
ScopedRecordView == IF trial="view" THEN s.displayed \in {0,s.scope} ELSE TRUE
=============================================================================
