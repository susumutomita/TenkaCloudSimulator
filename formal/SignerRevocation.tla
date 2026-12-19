------------------------------ MODULE SignerRevocation ------------------------------
EXTENDS Naturals
\* One signing profile, at most two signatures, one tracked job and the engine clock.
VARIABLES clock, firstEffective, profile, effective, key, signs, signedWhile, job, signedAt, revokedAt, firstRevokedAt,
          revokedFrom, wasRevoked, op, prior, permit, asked, shown, reported
state == <<profile,effective,key,signs,job,signedAt,revokedAt>>
vars == <<clock,firstEffective,profile,effective,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt,revokedFrom,wasRevoked,op,prior,permit,asked,shown,reported>>
None == 9
\* A job stays visible until six months after its signature expires: two steps of validity and one of grace.
Retention == 3
NoReport == [profile|->FALSE,job|->FALSE]
Init == /\ clock=0 /\ firstEffective=None /\ profile="active" /\ effective=None /\ key=0 /\ signs=0 /\ signedWhile="none"
        /\ job="none" /\ signedAt=0 /\ revokedAt=None /\ firstRevokedAt=None /\ revokedFrom="none"
        /\ wasRevoked=FALSE /\ op="none" /\ prior = <<>> /\ permit=TRUE
        /\ asked=0 /\ shown="absent" /\ reported=NoReport

\* Only a refused step keeps the state before it, which FailedWriteFrame compares.
\* Read results belong to the step that produced them.
Outcome(ok) == permit'=ok /\ prior'=IF ok THEN <<>> ELSE state
NoStatus == asked'=0 /\ reported'=NoReport
NoRead == NoStatus /\ shown'="absent"

Visible == job # "none" /\ clock < signedAt + Retention

Tick == /\ clock < 4 /\ clock' = clock + 1 /\ op'="tick" /\ Outcome(TRUE) /\ NoRead
        /\ UNCHANGED <<firstEffective,profile,effective,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt,revokedFrom,wasRevoked>>

Sign(allowed,valid,durable) ==
  LET ok == allowed /\ valid /\ durable /\ profile="active" /\ signs < 2
  IN /\ op'="sign" /\ Outcome(ok) /\ NoRead
     /\ signs'=IF ok THEN signs+1 ELSE signs
     /\ key'=IF ok /\ signs=0 THEN 1 ELSE key
     /\ signedWhile'=IF ok THEN profile ELSE signedWhile
     /\ job'=IF ok /\ job="none" THEN "signed" ELSE job
     /\ signedAt'=IF ok /\ job="none" THEN clock ELSE signedAt
     /\ UNCHANGED <<clock,firstEffective,profile,effective,revokedAt,firstRevokedAt,revokedFrom,wasRevoked>>

RevokeJob(allowed,valid,durable) ==
  LET ok == allowed /\ valid /\ durable /\ job="signed" /\ Visible
  IN /\ op'="revokeJob" /\ Outcome(ok) /\ NoRead
     /\ job'=IF ok THEN "revoked" ELSE job
     /\ revokedAt'=IF ok THEN clock ELSE revokedAt
     /\ firstRevokedAt'=IF ok /\ firstRevokedAt=None THEN clock ELSE firstRevokedAt
     /\ UNCHANGED <<clock,firstEffective,profile,effective,key,signs,signedWhile,signedAt,revokedFrom,wasRevoked>>

RevokeProfile(allowed,valid,durable,e) ==
  LET fresh == profile="active"
      repeat == profile="revoked" /\ e <= effective
      ok == allowed /\ valid /\ durable /\ e <= clock /\ (fresh \/ repeat)
  IN /\ op'="revokeProfile" /\ Outcome(ok) /\ NoRead
     /\ profile'=IF ok THEN "revoked" ELSE profile
     /\ effective'=IF ok THEN e ELSE effective
     /\ revokedFrom'=IF ok /\ fresh THEN profile ELSE revokedFrom
     /\ firstEffective'=IF ok /\ fresh THEN e ELSE firstEffective
     /\ wasRevoked'=(wasRevoked \/ ok)
     /\ UNCHANGED <<clock,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt>>

Cancel(allowed,valid,durable) ==
  LET ok == allowed /\ valid /\ durable /\ profile="active"
  IN /\ op'="cancel" /\ Outcome(ok) /\ NoRead
     /\ profile'=IF ok THEN "canceled" ELSE profile
     /\ UNCHANGED <<clock,firstEffective,effective,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt,revokedFrom,wasRevoked>>

ReadJob == /\ op'="readJob" /\ Outcome(TRUE) /\ NoStatus
           /\ shown'=IF Visible THEN "found" ELSE "absent"
           /\ UNCHANGED <<clock,firstEffective,profile,effective,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt,revokedFrom,wasRevoked>>

Status(t) == /\ op'="status" /\ Outcome(TRUE) /\ shown'="absent" /\ asked'=t
             /\ reported'=[profile|->(profile="revoked" /\ t > effective), job|->(job="revoked" /\ Visible)]
             /\ UNCHANGED <<clock,firstEffective,profile,effective,key,signs,signedWhile,job,signedAt,revokedAt,firstRevokedAt,revokedFrom,wasRevoked>>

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
\* The clock never moves back, so an effective time later than the clock at the
\* revocation shows up in the state right after it.
EffectiveNotFuture == profile = "revoked" => effective <= clock
EffectiveNeverLater == profile = "revoked" => effective <= firstEffective
\* Stated as separate implications, not as the formula the actions compute.
StatusMatchesState == op = "status" =>
    /\ (reported.profile => profile = "revoked")
    /\ ((profile = "revoked" /\ asked > effective) => reported.profile)
    /\ (asked <= effective => ~reported.profile)
    /\ (reported.job => job = "revoked")
    /\ ((job = "revoked" /\ clock < signedAt + Retention) => reported.job)
ExpiredNotShown == op = "readJob" =>
    /\ (shown = "found" => (job # "none" /\ clock < signedAt + Retention))
    /\ ((job # "none" /\ clock < signedAt + Retention) => shown = "found")
==========================================================================================
