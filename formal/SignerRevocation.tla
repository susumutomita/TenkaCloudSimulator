------------------------------ MODULE SignerRevocation ------------------------------
EXTENDS Naturals
\* One signing profile, at most two signatures, one tracked job and the engine clock.
VARIABLES clock, profile, effective, key, signs, signedWhile, job, signedAt, revokedAt, firstRevokedAt,
          revokedFrom, wasRevoked, op, prior, permit, asked, shown, reported
state == <<profile,effective,key,signs,job,signedAt,revokedAt>>
vars == <<clock,profile,effective,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt,revokedFrom,wasRevoked,op,prior,permit,asked,shown,reported>>
None == 9
Retention == 2
Init == /\ clock=0 /\ profile="active" /\ effective=None /\ key=0 /\ signs=0 /\ signedWhile="none"
        /\ job="none" /\ signedAt=0 /\ revokedAt=None /\ firstRevokedAt=None /\ revokedFrom="none"
        /\ wasRevoked=FALSE /\ op="none" /\ prior = <<"active",None,0,0,"none",0,None>> /\ permit=TRUE
        /\ asked=0 /\ shown="absent" /\ reported=[profile|->FALSE,job|->FALSE]

Visible == job # "none" /\ clock < signedAt + Retention

Tick == /\ clock < 4 /\ clock' = clock + 1 /\ op'="tick" /\ prior'=state /\ permit'=TRUE
        /\ UNCHANGED <<profile,effective,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt,revokedFrom,wasRevoked,asked,shown,reported>>

Sign(allowed,valid,durable) ==
  LET ok == allowed /\ valid /\ durable /\ profile="active" /\ signs < 2
  IN /\ op'="sign" /\ prior'=state /\ permit'=ok
     /\ signs'=IF ok THEN signs+1 ELSE signs
     /\ key'=IF ok /\ signs=0 THEN 1 ELSE key
     /\ signedWhile'=IF ok THEN profile ELSE signedWhile
     /\ job'=IF ok /\ job="none" THEN "signed" ELSE job
     /\ signedAt'=IF ok /\ job="none" THEN clock ELSE signedAt
     /\ UNCHANGED <<clock,profile,effective,revokedAt,firstRevokedAt,revokedFrom,wasRevoked,asked,shown,reported>>

RevokeJob(allowed,valid,durable) ==
  LET ok == allowed /\ valid /\ durable /\ job="signed" /\ Visible
  IN /\ op'="revokeJob" /\ prior'=state /\ permit'=ok
     /\ job'=IF ok THEN "revoked" ELSE job
     /\ revokedAt'=IF ok THEN clock ELSE revokedAt
     /\ firstRevokedAt'=IF ok /\ firstRevokedAt=None THEN clock ELSE firstRevokedAt
     /\ UNCHANGED <<clock,profile,effective,key,signs,signedWhile,signedAt,revokedFrom,wasRevoked,asked,shown,reported>>

RevokeProfile(allowed,valid,durable,e) ==
  LET ok == allowed /\ valid /\ durable /\ profile="active"
  IN /\ op'="revokeProfile" /\ prior'=state /\ permit'=ok
     /\ profile'=IF ok THEN "revoked" ELSE profile
     /\ effective'=IF ok THEN e ELSE effective
     /\ revokedFrom'=IF ok THEN profile ELSE revokedFrom
     /\ wasRevoked'=(wasRevoked \/ ok)
     /\ UNCHANGED <<clock,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt,asked,shown,reported>>

Cancel(allowed,valid,durable) ==
  LET ok == allowed /\ valid /\ durable /\ profile="active"
  IN /\ op'="cancel" /\ prior'=state /\ permit'=ok
     /\ profile'=IF ok THEN "canceled" ELSE profile
     /\ UNCHANGED <<clock,effective,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt,revokedFrom,wasRevoked,asked,shown,reported>>

ReadJob == /\ op'="readJob" /\ prior'=state /\ permit'=TRUE
           /\ shown'=IF Visible THEN "found" ELSE "absent"
           /\ UNCHANGED <<clock,profile,effective,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt,revokedFrom,wasRevoked,asked,reported>>

Status(t) == /\ op'="status" /\ prior'=state /\ permit'=TRUE /\ asked'=t
             /\ reported'=[profile|->(profile="revoked" /\ t > effective), job|->(job="revoked" /\ Visible)]
             /\ UNCHANGED <<clock,profile,effective,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt,revokedFrom,wasRevoked,shown>>

Next == Tick \/ ReadJob
        \/ (\E t \in 0..4 : Status(t))
        \/ (\E a,v,d \in BOOLEAN : Sign(a,v,d) \/ RevokeJob(a,v,d) \/ Cancel(a,v,d))
        \/ (\E a,v,d \in BOOLEAN, e \in 0..4 : RevokeProfile(a,v,d,e))
        \/ UNCHANGED vars

TypeOK == /\ clock \in 0..4 /\ profile \in {"active","canceled","revoked"} /\ key \in 0..2 /\ signs \in 0..2
          /\ job \in {"none","signed","revoked"} /\ permit \in BOOLEAN
KeyStable == key \in 0..1 /\ (signs > 0 => key = 1)
SignOnlyActive == signs > 0 => signedWhile = "active"
RevocationRecordKept == job = "revoked" => revokedAt = firstRevokedAt
RevokedOnlyFromActive == profile = "revoked" => revokedFrom = "active"
RevokedStays == wasRevoked => profile = "revoked"
FailedWriteFrame == ~permit => state = prior
StatusMatchesState == op = "status" => reported = [profile|->(profile="revoked" /\ asked > effective), job|->(job="revoked" /\ Visible)]
ExpiredNotShown == op = "readJob" => (shown = "found" <=> (job # "none" /\ clock < signedAt + Retention))
==========================================================================================
