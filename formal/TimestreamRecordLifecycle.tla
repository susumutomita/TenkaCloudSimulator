---------------------- MODULE TimestreamRecordLifecycle ----------------------
EXTENDS Naturals
VARIABLE s
Init == s = [epoch |-> 1, version |-> 1, peer |-> 1, saved |-> 0,
             pageEpoch |-> 0, actor |-> 0, returned |-> 0, accepted |-> 0,
             expected |-> 1, wantRead |-> 0, wantAccepted |-> 0]
Write(v, grant, commit) ==
 LET allowed == grant /\ commit /\ v > s.version
     actual == IF allowed THEN v ELSE s.version
     receipt == IF allowed THEN 1 ELSE 0
 IN s' = [s EXCEPT !.version = actual, !.peer = s.peer,
          !.accepted = receipt, !.wantAccepted = IF grant /\ commit /\ v > s.version THEN 1 ELSE 0,
          !.expected = IF grant /\ commit /\ v > s.version THEN v ELSE s.version]
Partial(grant, commit) ==
 LET ok == grant /\ commit /\ s.version < 2
 IN s' = [s EXCEPT !.version = IF ok THEN 2 ELSE s.version,
          !.accepted = IF ok THEN 1 ELSE 0, !.wantAccepted = IF grant /\ commit /\ s.version < 2 THEN 1 ELSE 0,
          !.expected = IF grant /\ commit /\ s.version < 2 THEN 2 ELSE s.version]
Start(a, grant) ==
 s' = [s EXCEPT !.saved = IF grant THEN s.version ELSE s.saved,
       !.pageEpoch = IF grant THEN s.epoch ELSE s.pageEpoch, !.actor = IF grant THEN a ELSE s.actor]
Read(a, grant) ==
 LET authorized == grant /\ a = s.actor /\ s.pageEpoch = s.epoch
 IN s' = [s EXCEPT !.returned = IF authorized THEN s.saved ELSE 0,
          !.wantRead = IF grant /\ a = s.actor /\ s.pageEpoch = s.epoch THEN s.saved ELSE 0]
Retire ==
 /\ s.epoch = 1
 /\ s' = [s EXCEPT !.version=0, !.epoch=2, !.expected=0, !.saved=0, !.pageEpoch=0, !.actor=0]
Expire == s' = [s EXCEPT !.version = 0, !.expected = 0]
Next == \/ \E v \in {1,2}, grant \in BOOLEAN, commit \in BOOLEAN : Write(v, grant, commit)
        \/ \E grant \in BOOLEAN, commit \in BOOLEAN : Partial(grant, commit)
        \/ \E a \in {1,2}, grant \in BOOLEAN : Start(a, grant) \/ Read(a, grant)
        \/ Retire \/ Expire
TypeOK == /\ s.epoch \in {1,2} /\ s.version \in 0..2 /\ s.saved \in 0..2
          /\ s.actor \in 0..2 /\ s.pageEpoch \in 0..2 /\ s.returned \in 0..2
          /\ s.peer \in 0..2 /\ s.accepted \in 0..2
VersionAgreement == s.version = s.expected
CommittedCount == s.accepted = s.wantAccepted
PeerFrame == s.peer = 1
ScopedSnapshot == s.returned = s.wantRead
RetiredSnapshot == s.pageEpoch = 0 => s.saved = 0
Spec == Init /\ [][Next]_s
=============================================================================
