--------------------- MODULE FederatedPoolSignIn ---------------------
EXTENDS Naturals
\* One SAML request of one browser, for a pool that the AWS Emulator owns and
\* that requires MFA. The simulator can stop between any two steps.
VARIABLES pending, answer, phase, deliveries, takes, codes, mfa, mark, up, choice
signin == <<pending, answer, phase, deliveries, takes, codes>>
pool == <<mfa, mark, choice>>
vars == <<signin, pool, up>>

Answers == [valid : BOOLEAN, own : BOOLEAN, allowed : BOOLEAN]
NoAnswer == [valid |-> FALSE, own |-> FALSE, allowed |-> FALSE]
Terminal == {"done", "refused", "lost"}

Init ==
  /\ pending = TRUE /\ answer = NoAnswer /\ phase = "waiting" /\ deliveries = 0 /\ takes = 0 /\ codes = 0
  /\ mfa = "ON" /\ mark = FALSE /\ up = TRUE /\ choice = "none"

\* Only the browser that began the sign-in uses the request, and only once.
Takes(a) == pending /\ a.own
Deliver ==
  /\ up /\ deliveries < 2 /\ phase \in {"waiting"} \cup Terminal
  /\ deliveries' = deliveries + 1
  /\ \E a \in Answers :
       IF Takes(a) THEN pending' = FALSE /\ answer' = a /\ phase' = "taken" /\ takes' = takes + 1
       ELSE UNCHANGED <<pending, answer, phase, takes>>
  /\ UNCHANGED <<codes, pool, up>>

Accepts == answer.valid
Verify ==
  /\ up /\ phase = "taken"
  /\ phase' = IF Accepts THEN "verified" ELSE "refused"
  /\ UNCHANGED <<pending, answer, deliveries, takes, codes, pool, up>>

TriggerAllows == answer.allowed
Trigger ==
  /\ up /\ phase = "verified"
  /\ phase' = IF TriggerAllows THEN "allowed" ELSE "refused"
  /\ UNCHANGED <<pending, answer, deliveries, takes, codes, pool, up>>

\* The owner can refuse any change below, or make it and lose the answer.
Mark ==
  /\ up /\ phase = "allowed" /\ mfa = "ON"
  /\ \/ phase' = "marked" /\ mark' = TRUE
     \/ phase' = "refused" /\ mark' \in BOOLEAN
  /\ UNCHANGED <<pending, answer, deliveries, takes, codes, mfa, up, choice>>

\* The restoration follows in both cases.
Lift ==
  /\ up /\ phase = "marked"
  /\ \/ phase' = "lifted" /\ mfa' = "OPTIONAL"
     \/ phase' = "failed" /\ mfa' \in {"ON", "OPTIONAL"}
  /\ UNCHANGED <<pending, answer, deliveries, takes, codes, mark, up, choice>>

SignIn ==
  /\ up /\ phase = "lifted"
  /\ phase' \in {"signed", "failed"}
  /\ UNCHANGED <<pending, answer, deliveries, takes, codes, pool, up>>

Restored == IF mfa = "OPTIONAL" THEN "ON" ELSE mfa
Restore ==
  /\ up /\ phase \in {"signed", "failed", "repairing"}
  /\ \/ mfa' = Restored /\ phase' = IF phase = "signed" THEN "restored" ELSE "undone"
     \/ mfa' \in {mfa, Restored} /\ phase' = "repairing"
  /\ UNCHANGED <<pending, answer, deliveries, takes, codes, mark, up, choice>>

\* The browser gets the code after the pool is as it was. After a failure it
\* gets none, and the repair repeats both steps.
Unmark ==
  /\ up /\ phase \in {"restored", "undone"}
  /\ \/ /\ mark' = FALSE
        /\ phase' = IF phase = "restored" THEN "done" ELSE "refused"
        /\ codes' = IF phase = "restored" THEN codes + 1 ELSE codes
     \/ mark' \in {mark, FALSE} /\ phase' = "repairing" /\ codes' = codes
  /\ UNCHANGED <<pending, answer, deliveries, takes, mfa, up, choice>>

\* Waiting requests and sign-ins in progress live in memory.
Stop ==
  /\ up /\ up' = FALSE
  /\ pending' = FALSE
  /\ phase' = IF phase \in Terminal THEN phase ELSE "lost"
  /\ UNCHANGED <<answer, deliveries, takes, codes, pool>>
Choose ==
  /\ ~up /\ choice = "none"
  /\ choice' = "OFF" /\ mfa' = "OFF"
  /\ UNCHANGED <<signin, mark, up>>
Start == ~up /\ up' = TRUE /\ UNCHANGED <<signin, pool>>

Recover ==
  /\ up /\ phase \in Terminal /\ mark
  /\ IF mfa # Restored THEN mfa' \in {mfa, Restored} /\ mark' = mark
     ELSE mark' \in {mark, FALSE} /\ mfa' = mfa
  /\ UNCHANGED <<signin, up, choice>>

Next == Deliver \/ Verify \/ Trigger \/ Mark \/ Lift \/ SignIn \/ Restore \/ Unmark
        \/ Stop \/ Choose \/ Start \/ Recover \/ (phase \in Terminal /\ UNCHANGED vars)

TypeOK ==
  /\ answer \in Answers /\ deliveries \in 0..2 /\ takes \in 0..2 /\ codes \in 0..2
  /\ phase \in {"waiting", "taken", "verified", "allowed", "marked", "lifted", "signed", "failed", "restored", "undone", "repairing"} \cup Terminal
  /\ mfa \in {"ON", "OPTIONAL", "OFF"} /\ choice \in {"none", "OFF"} /\ {pending, mark, up} \subseteq BOOLEAN
Granted == mfa = "OPTIONAL" \/ codes > 0
ValidAnswerOnly == Granted => answer.valid
OwnBrowserOnly == answer # NoAnswer => answer.own
TriggerObeyed == Granted => answer.allowed
OneUse == takes <= 1 /\ codes <= 1 /\ (phase \notin {"waiting", "lost"} => ~pending)
LiftIsMarked == mfa = "OPTIONAL" => mark
CodeAfterRestore == phase = "done" \/ codes > 0 => phase = "done" /\ mfa # "OPTIONAL"
RefusedAfterRestore == phase = "refused" => mfa # "OPTIONAL"
ChoiceStays == choice = "OFF" => mfa = "OFF"
======================================================================
