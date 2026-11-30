----------------------------- MODULE LocalSAMLSignout -----------------------------
EXTENDS Naturals

\* Bounded symbolic session/response gates, not a TLS, SAML or SQL proof.
CONSTANT Steps
VARIABLE s

Sessions == {"empty", "active", "ended"}
Results == {"none", "refused", "redirected", "finished"}
Inputs == {"exact", "wrongBrowser", "wrongClient", "wrongReturn", "wrongOrigin",
           "staleRequest", "unsigned", "wrongTrust", "expired", "partial"}
Init ==
  s = [step |-> 0, enabled |-> FALSE, configured |-> FALSE, started |-> FALSE,
       session |-> "empty", request |-> FALSE, latest |-> "none",
       acceptedInput |-> "none", consumed |-> FALSE, retired |-> FALSE]

Enable ==
  /\ s.step = 0
  /\ s' = [s EXCEPT !.step = @+1, !.enabled = TRUE]

Configure(signout, exact) ==
  /\ ~s.retired /\ s.session = "empty" /\ ~s.started
  /\ LET accept == s.enabled /\ signout /\ exact
     IN s' = [s EXCEPT !.step = @+1, !.configured = accept,
                       !.latest = IF accept THEN "none" ELSE "refused",
                       !.acceptedInput = "none"]

Login ==
  /\ s.enabled /\ s.configured /\ ~s.started /\ ~s.retired /\ s.session = "empty"
  /\ s' = [s EXCEPT !.step = @+1, !.started = TRUE, !.session = "active",
                    !.latest = "none", !.acceptedInput = "none"]

Start(input) ==
  /\ LET admit == s.enabled /\ s.configured /\ s.session = "active" /\ ~s.request /\ input = "exact"
     IN s' = [s EXCEPT !.step = @+1, !.request = @ \/ admit,
                       !.latest = IF admit THEN "redirected" ELSE "refused",
                       !.acceptedInput = IF admit THEN input ELSE "none"]

Finish(input) ==
  /\ LET admit == s.enabled /\ s.configured /\ s.session = "active" /\ s.request /\ input = "exact"
     IN s' = [s EXCEPT !.step = @+1, !.session = IF admit THEN "ended" ELSE @,
                       !.request = @ /\ ~admit, !.consumed = @ \/ admit,
                       !.latest = IF admit THEN "finished" ELSE "refused",
                       !.acceptedInput = IF admit THEN input ELSE "none"]

Retire ==
  /\ s.enabled /\ ~s.retired
  /\ s' = [s EXCEPT !.step = @+1, !.request = FALSE, !.session = "empty",
                    !.configured = FALSE, !.retired = TRUE,
                    !.latest = "none", !.acceptedInput = "none"]

Next ==
  /\ s.step < Steps
  /\ (Enable \/ (\E e,c \in BOOLEAN : Configure(e,c)) \/ Login \/
       (\E i \in Inputs : Start(i) \/ Finish(i)) \/ Retire)

TypeOK ==
  /\ s.step \in 0..Steps
  /\ \A p \in {s.enabled,s.configured,s.started,s.request,s.consumed,s.retired} : p \in BOOLEAN
  /\ s.session \in Sessions /\ s.latest \in Results /\ s.acceptedInput \in Inputs \cup {"none"}

ExplicitOptIn == ~s.enabled => (~s.configured /\ s.session = "empty" /\ ~s.request /\ ~s.consumed)
PendingBoundToSession == s.request => s.enabled /\ s.configured /\ s.session = "active"
ExactAdmission == s.latest \in {"redirected","finished"} => s.acceptedInput = "exact"
FinishedConsumes ==
  /\ (s.latest = "finished" => s.session = "ended" /\ ~s.request /\ s.consumed)
  /\ (s.consumed /\ ~s.retired => s.session = "ended" /\ ~s.request)
RetirementFences == s.retired => s.session = "empty" /\ ~s.request /\ ~s.configured

=============================================================================
