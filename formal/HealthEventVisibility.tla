------------------------- MODULE HealthEventVisibility -------------------------
EXTENDS Naturals
VARIABLES clock, cfg, resp
vars == <<clock,cfg,resp>>
Me == "me"
Accounts == {"me","other"}
Events == {"e1","e2"}
None == 99
Retention == 2
MaxClock == 4
Statuses == {"none","upcoming","open","closed"}

\* One operator-supplied event: its scope, affected accounts, start, end and
\* the accounts that own its entities. The file is read once and never changes.
Valid(c) == /\ (c.scope = "PUBLIC") = (c.accts = {})
            /\ c.ents \subseteq (IF c.scope = "PUBLIC" THEN Accounts ELSE c.accts)
            /\ (c.end = None \/ c.end > c.start)
Configs == {c \in [scope: {"PUBLIC","ACCOUNT"}, accts: SUBSET Accounts, start: 0..1, end: {None,2},
                   ents: SUBSET Accounts] : Valid(c)}

Visible(e, t) == /\ (cfg[e].scope = "PUBLIC" \/ Me \in cfg[e].accts)
                 /\ (cfg[e].end = None \/ t < cfg[e].end + Retention)
Status(e, t) == IF t < cfg[e].start THEN "upcoming"
                ELSE IF cfg[e].end # None /\ t >= cfg[e].end THEN "closed" ELSE "open"

Empty == [at |-> 0, denied |-> FALSE, events |-> {}, status |-> [e \in Events |-> "none"], entities |-> {}]

Init == clock = 0 /\ cfg \in [Events -> Configs] /\ resp = Empty

Tick == clock < MaxClock /\ clock' = clock + 1 /\ UNCHANGED <<cfg,resp>>

\* A read evaluates every event against the clock at the time of the request.
\* A denied read answers before any lookup and discloses nothing.
Describe(allowed) ==
  /\ resp' = IF ~allowed
             THEN [Empty EXCEPT !.at = clock, !.denied = TRUE]
             ELSE LET vis == {e \in Events : Visible(e, clock)}
                  IN [at |-> clock, denied |-> FALSE, events |-> vis,
                      status |-> [e \in Events |-> IF e \in vis THEN Status(e, clock) ELSE "none"],
                      entities |-> {<<e, a>> \in vis \X Accounts : a \in cfg[e].ents /\ a = Me}]
  /\ UNCHANGED <<clock,cfg>>

Next == Tick \/ (\E allowed \in BOOLEAN : Describe(allowed))

TypeOK == /\ clock \in 0..MaxClock /\ resp.at \in 0..MaxClock /\ resp.events \subseteq Events
          /\ resp.status \in [Events -> Statuses] /\ resp.entities \subseteq (Events \X Accounts)
VisibleOnlyToAffected == \A e \in resp.events : cfg[e].scope = "PUBLIC" \/ Me \in cfg[e].accts
EntitiesOfOwnAccount == \A p \in resp.entities : p[2] = Me /\ p[1] \in resp.events /\ p[2] \in cfg[p[1]].ents
StatusFollowsClock == \A e \in resp.events :
  /\ (resp.status[e] = "upcoming") <=> (resp.at < cfg[e].start)
  /\ (resp.status[e] = "closed") <=> (resp.at >= cfg[e].start /\ cfg[e].end # None /\ resp.at >= cfg[e].end)
  /\ resp.status[e] \in {"upcoming","open","closed"}
RetentionBound == \A e \in resp.events : cfg[e].end = None \/ resp.at < cfg[e].end + Retention
DeniedDisclosesNothing == resp.denied => (resp.events = {} /\ resp.entities = {})
=============================================================================
