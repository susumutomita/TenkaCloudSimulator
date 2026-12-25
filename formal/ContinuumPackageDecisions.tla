---------------------- MODULE ContinuumPackageDecisions ----------------------
EXTENDS Naturals
VARIABLES malicious, rule, exc, time, dec, kept
vars == <<malicious,rule,exc,time,dec,kept>>
Modes == {"AUDIT","ENFORCE"}
Targets == {"rule","baseline"}
None == [pkg |-> "none", mode |-> "NONE"]
NoException == [t \in Targets |-> None]
Undecided == [mode |-> "undecided", reason |-> "undecided", facts |-> [rule |-> "none", exc |-> NoException, time |-> 0]]

\* One package is evaluated. The one customer rule names it; the baseline
\* matches it when the operator's file says that it is malicious.
Init == /\ malicious \in BOOLEAN
        /\ rule = "none" /\ exc = NoException /\ time = 0
        /\ dec = Undecided /\ kept = Undecided

\* Every exception expires at time 1.
Active(t) == exc[t] # None /\ time < 1
Lifted(t) == Active(t) /\ exc[t].pkg = "this"

CreatePolicy(m) == /\ rule = "none" /\ rule' = m
                   /\ UNCHANGED <<malicious,exc,time,dec,kept>>
UpdatePolicy(m) == /\ rule # "none" /\ m # rule
                   /\ ~Active("rule")
                   /\ rule' = m /\ UNCHANGED <<malicious,exc,time,dec,kept>>
DeletePolicy == /\ rule # "none" /\ rule' = "none"
                /\ exc' = [exc EXCEPT !["rule"] = None]
                /\ UNCHANGED <<malicious,time,dec,kept>>
CreateException(t, p) == /\ time < 1 /\ exc[t] = None /\ (t = "rule" => rule # "none")
                         /\ exc' = [exc EXCEPT ![t] = [pkg |-> p, mode |-> IF t = "rule" THEN rule ELSE "ENFORCE"]]
                         /\ UNCHANGED <<malicious,rule,time,dec,kept>>
DeleteException(t) == /\ exc[t] # None /\ exc' = [exc EXCEPT ![t] = None]
                      /\ UNCHANGED <<malicious,rule,time,dec,kept>>

\* CreatePackageDecision. facts records what the decision was computed from.
Denied == malicious /\ ~Lifted("baseline")
Matched == rule # "none" /\ ~Lifted("rule")
Verdict == [mode |-> IF Denied THEN "ENFORCE" ELSE IF Matched THEN rule ELSE "NONE",
            reason |-> IF Denied THEN "MALICIOUS_PACKAGE" ELSE IF Matched THEN "POLICY_RULE_MATCHED" ELSE "NO_DENY_MATCH",
            facts |-> [rule |-> rule, exc |-> exc, time |-> time]]
Decide == /\ dec = Undecided /\ dec' = Verdict /\ kept' = dec'
          /\ UNCHANGED <<malicious,rule,exc,time>>
Tick == /\ time = 0 /\ time' = 1 /\ UNCHANGED <<malicious,rule,exc,dec,kept>>

Next == (\E m \in Modes : CreatePolicy(m) \/ UpdatePolicy(m)) \/ DeletePolicy
        \/ (\E t \in Targets, p \in {"this","other"} : CreateException(t, p))
        \/ (\E t \in Targets : DeleteException(t)) \/ Tick \/ Decide \/ UNCHANGED vars

TypeOK == /\ malicious \in BOOLEAN /\ rule \in Modes \cup {"none"} /\ time \in 0..1
          /\ exc \in [Targets -> [pkg : {"this","other"}, mode : Modes] \cup {None}]
          /\ dec.mode \in Modes \cup {"NONE","undecided"}
Decided == dec # Undecided
Excepted(t) == dec.facts.exc[t].pkg = "this" /\ dec.facts.time = 0
BaselineDeniesUnlessExcepted == Decided /\ malicious /\ ~Excepted("baseline") => dec.mode = "ENFORCE" /\ dec.reason = "MALICIOUS_PACKAGE"
ExceptionLiftsOnlyItsRule == Decided /\ dec.facts.rule # "none" /\ ~Excepted("rule") => dec.mode \in {dec.facts.rule,"ENFORCE"}
NoInformationNoDenial == Decided /\ dec.facts.rule = "none" /\ ~malicious => dec.mode = "NONE"
ReasonFollowsMode == Decided => ((dec.mode = "NONE") = (dec.reason = "NO_DENY_MATCH"))
DecisionIsImmutable == dec = kept
ExceptionNeedsItsPolicy == exc["rule"] # None => rule # "none"
ExceptedRuleStays == Active("rule") => rule = exc["rule"].mode
=============================================================================
