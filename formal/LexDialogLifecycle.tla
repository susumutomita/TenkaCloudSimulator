--------------------------- MODULE LexDialogLifecycle ---------------------------
\* Amazon Lex V2 in the simulator: a locale is built from its DRAFT, a version
\* copies only a finished successful build, an alias names an existing version,
\* and one session runs the fixed dialog of lex_runtime.go against the alias:
\* recognize the intent, elicit the required slots in order, re-prompt until
\* MaxRetries is used up and then fall back, and close as ReadyForFulfillment.
\* Sessions expire TTL after their last use. Every request may be denied.
EXTENDS Naturals

CONSTANTS Slots, MaxRetries, TTL, T, MaxTime

VARIABLES now, build, versions, alias, session, last

vars == <<now, build, versions, alias, session, last>>
store == <<build, versions, alias, session>>

Fallback == "Fallback"
Order == <<"s1", "s2">>
NoBuild == [state |-> "none", since |-> 0]
Idle == [live |-> FALSE, intent |-> "none", filled |-> {}, action |-> "none", slot |-> "none", attempts |-> 0, touched |-> 0, state |-> "none"]

\* The evaluated build status of lexBuildState.
BuildStatus == IF build.state = "none" THEN "NotBuilt"
               ELSE IF now - build.since < T THEN "Building"
               ELSE IF build.state = "fails" THEN "Failed" ELSE "Built"

Expired == session.live /\ now - session.touched >= TTL
Live == session.live /\ ~Expired

\* The next required slot without a value, or "none".
NextSlot(filled) == IF Order[1] \notin filled THEN Order[1] ELSE IF Order[2] \notin filled THEN Order[2] ELSE "none"

\* lexAdvance, written apart from NextSlot so that a mutant can change one.
Advance(s) == LET k == IF "s1" \notin s.filled THEN "s1" ELSE IF "s2" \notin s.filled THEN "s2" ELSE "none" IN
  IF k = "none" THEN [s EXCEPT !.action = "Close", !.slot = "none", !.attempts = 0, !.state = "ReadyForFulfillment"]
  ELSE [s EXCEPT !.action = "ElicitSlot", !.slot = k, !.attempts = IF s.slot = k THEN s.attempts ELSE 0, !.state = "InProgress"]

FallbackSession(s) == [s EXCEPT !.intent = Fallback, !.filled = {}, !.action = "Close", !.slot = "none", !.attempts = 0, !.state = "ReadyForFulfillment"]

\* One input. matched: the utterance matches the intent; fill: the slots the
\* utterance or the answer resolves; valid: an elicited answer resolves.
Dialog(s, matched, fill, valid) ==
  IF s.action = "ElicitSlot" /\ s.state = "InProgress" THEN
    IF valid THEN Advance([s EXCEPT !.filled = s.filled \cup {s.slot}, !.attempts = 0])
    ELSE IF s.attempts >= MaxRetries THEN FallbackSession(s)
    ELSE [s EXCEPT !.attempts = s.attempts + 1]
  ELSE IF matched THEN Advance([s EXCEPT !.intent = "Order", !.filled = fill, !.slot = "none", !.attempts = 0])
  ELSE FallbackSession(s)

Record(op, ok, denied, guard, prior) == last' = [op |-> op, ok |-> ok, denied |-> denied, guard |-> guard, prior |-> prior]

Attempt(op, admit, guard, effect) ==
  \E denied \in BOOLEAN :
    LET ok == ~denied /\ admit IN
    /\ IF ok THEN effect ELSE UNCHANGED store
    /\ Record(op, ok, denied, guard, session)
    /\ UNCHANGED now

Tick == /\ now < MaxTime /\ now' = now + 1 /\ last' = [last EXCEPT !.op = "tick"] /\ UNCHANGED store

Build(fails) == Attempt("build", BuildStatus # "Building", BuildStatus # "Building",
  /\ build' = [state |-> IF fails THEN "fails" ELSE "succeeds", since |-> now] /\ UNCHANGED <<versions, alias, session>>)

\* A version copies only a finished, successful build.
CreateVersion == Attempt("version", "Built" = BuildStatus /\ versions < 2, BuildStatus = "Built" /\ versions < 2,
  /\ versions' = versions + 1 /\ UNCHANGED <<build, alias, session>>)

\* An alias names an existing version; 0 is no version.
SetAlias(v) == Attempt("alias", v <= versions, v <= versions,
  /\ alias' = v /\ UNCHANGED <<build, versions, session>>)

\* Deleting the newest version is refused while the alias names it.
DeleteVersion == Attempt("deleteVersion", versions > 0 /\ alias # versions, versions > 0 /\ alias # versions,
  /\ versions' = versions - 1 /\ UNCHANGED <<build, alias, session>>)

Recognize(matched, fill, valid) == Attempt("recognize", alias # 0, alias # 0,
  /\ LET start == IF Live /\ session.action # "Close" THEN session ELSE [Idle EXCEPT !.live = TRUE] IN
     session' = [Dialog(start, matched, fill, valid) EXCEPT !.live = TRUE, !.touched = now]
  /\ UNCHANGED <<build, versions, alias>>)

DeleteSession == Attempt("deleteSession", Live, Live,
  /\ session' = Idle /\ UNCHANGED <<build, versions, alias>>)

Init == /\ now = 0 /\ build = NoBuild /\ versions = 0 /\ alias = 0 /\ session = Idle
        /\ last = [op |-> "none", ok |-> FALSE, denied |-> FALSE, guard |-> FALSE, prior |-> Idle]

Next == \/ Tick \/ CreateVersion \/ DeleteVersion \/ DeleteSession
        \/ \E fails \in BOOLEAN : Build(fails)
        \/ \E v \in 0..2 : SetAlias(v)
        \/ \E matched, valid \in BOOLEAN, fill \in SUBSET {"s1", "s2"} : Recognize(matched, fill, valid)

TypeOK == /\ now \in 0..MaxTime /\ versions \in 0..2 /\ alias \in 0..2
          /\ session.filled \subseteq {"s1", "s2"} /\ build.state \in {"none", "fails", "succeeds"}

\* A denial changes nothing.
DeniedFrame == last.denied => ~last.ok
\* The alias never names a version that does not exist.
AliasTarget == alias <= versions
\* The bot never claims to have fulfilled an intent.
NeverFulfilled == session.state # "Fulfilled"
\* An elicited slot is always the next required slot without a value.
ElicitNext == session.action = "ElicitSlot" => (session.slot = NextSlot(session.filled) /\ session.slot # "none" /\ session.state = "InProgress")
\* An intent other than the fallback closes only with every required slot.
CloseComplete == (session.action = "Close" /\ session.intent # Fallback) => (session.filled = {"s1", "s2"} /\ session.state = "ReadyForFulfillment")
\* A prompt is repeated at most MaxRetries times; then the fallback intent closes the dialog.
RetryBound == session.attempts <= MaxRetries
\* Only an attempt whose documented guard held changes the store.
GuardedChange == last.ok => last.guard
=============================================================================
