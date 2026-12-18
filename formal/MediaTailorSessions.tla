---------------------------- MODULE MediaTailorSessions ----------------------------
\* Ad insertion sessions of one AWS Elemental MediaTailor playback
\* configuration name. The configuration can be created, replaced and
\* deleted; a creation gets a new sequence number and a session belongs to the
\* sequence number it started under. Two sessions, a quota of one live
\* session, a clock of four ticks and a manifest duration of one or two ticks.
\* Every request is authorized or denied for s3:GetObject on the origin; a
\* refused request must leave the state as it was.
EXTENDS Naturals

S == {"s1", "s2"}
T == 4
Quota == 1
FirstLife == 2
NoSession == [live |-> FALSE, seq |-> 0, exp |-> 0]

VARIABLES st, prev, outcome, served

vars == <<st, prev, outcome, served>>

State == [now: 0..T, cfg: [live: BOOLEAN, seq: 0..3], next: 0..3,
          ses: [S -> [live: BOOLEAN, seq: 0..3, exp: 0..T]]]

Init ==
    /\ st = [now |-> 0, cfg |-> [live |-> FALSE, seq |-> 0], next |-> 0, ses |-> [s \in S |-> NoSession]]
    /\ prev = st
    /\ outcome = "ok"
    /\ served = "none"

\* A request commits its change only when it is valid and, for playback,
\* the origin read is allowed.
Step(permit, valid, next) ==
    /\ prev' = st
    /\ outcome' = IF permit /\ valid THEN "ok" ELSE "refused"
    /\ st' = IF permit /\ valid THEN next ELSE st
    /\ served' = "none"

Min(a, b) == IF a < b THEN a ELSE b
Expired(s) == st.ses[s].live /\ st.now >= st.ses[s].exp
Current(s) == st.ses[s].live /\ ~Expired(s)
Belongs(s) == st.cfg.live /\ st.ses[s].seq = st.cfg.seq
LiveCount(ses) == IF \A s \in S : ~ses[s].live \/ st.now >= ses[s].exp THEN 0
                  ELSE IF \A s \in S : ses[s].live /\ st.now < ses[s].exp THEN 2 ELSE 1
\* Starting a session first removes expired ones.
Cleaned == [s \in S |-> IF Expired(s) THEN NoSession ELSE st.ses[s]]

PutConfig ==
    IF st.cfg.live
    THEN Step(TRUE, TRUE, st)
    ELSE Step(TRUE, st.next < 3, [st EXCEPT !.cfg = [live |-> TRUE, seq |-> st.next + 1], !.next = st.next + 1])

DeleteConfig == Step(TRUE, st.cfg.live, [st EXCEPT !.cfg.live = FALSE])

Start(s, permit) ==
    Step(permit, st.cfg.live /\ ~Current(s) /\ LiveCount(Cleaned) < Quota,
         [st EXCEPT !.ses = [Cleaned EXCEPT ![s] = [live |-> TRUE, seq |-> st.cfg.seq, exp |-> Min(T, st.now + FirstLife)]]])

\* A media playlist of d ticks gives the session ten times d; scaled to d here.
Play(s, d, permit) ==
    /\ prev' = st
    /\ outcome' = IF permit /\ Current(s) /\ Belongs(s) THEN "ok" ELSE "refused"
    /\ st' = IF permit /\ Current(s) /\ Belongs(s) THEN [st EXCEPT !.ses[s].exp = Min(T, st.now + d)] ELSE st
    /\ served' = IF permit /\ Current(s) /\ Belongs(s) THEN s ELSE "none"

Tick ==
    /\ st.now < T
    /\ prev' = st
    /\ outcome' = "tick"
    /\ st' = [st EXCEPT !.now = st.now + 1]
    /\ served' = "none"

Next ==
    \/ Tick
    \/ PutConfig
    \/ DeleteConfig
    \/ \E s \in S, permit \in BOOLEAN : Start(s, permit)
    \/ \E s \in S, d \in {1, 2}, permit \in BOOLEAN : Play(s, d, permit)

TypeOK == st \in State /\ prev \in State /\ outcome \in {"ok", "refused", "tick"} /\ served \in S \cup {"none"}

\* A served playlist came from a session that was live, not expired, and
\* belonged to the configuration as it then existed.
ServedOnlyCurrent ==
    served # "none" =>
        /\ prev.ses[served].live
        /\ prev.now < prev.ses[served].exp
        /\ prev.cfg.live
        /\ prev.cfg.seq = prev.ses[served].seq

\* No more live sessions than the quota.
WithinQuota == LiveCount(st.ses) <= Quota

\* Sequence numbers only grow, so a re-created configuration never adopts an
\* older session.
FreshSequence == \A s \in S : st.ses[s].live => st.ses[s].seq <= st.next

\* A refused request changes nothing; the clock moves only on its own.
RefusedFrame == outcome = "refused" => st = prev
ClockFrame == outcome = "tick" => [st EXCEPT !.now = prev.now] = prev
=============================================================================
