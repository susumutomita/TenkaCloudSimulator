---------------------- MODULE LocalBrowserAdmission ----------------------
\* Browser decisions and SP enrollment are independent. An authorization
\* redirect does not establish a session at the synthetic identity provider.
VARIABLES enabled, bound, first, request, routed, signer, started
SPs == {"a", "b"}
Reads == {"apiGet", "apiOptions", "discovery", "authorize"}
Requests == Reads \cup {"unknownHost", "offsiteReturn", "credentials", "write"}

Init ==
    /\ enabled \in BOOLEAN
    /\ bound = "none" /\ first = "none"
    /\ request = "write" /\ routed = FALSE
    /\ signer = "none" /\ started = FALSE

Enroll ==
    /\ bound = "none"
    /\ bound' \in SPs
    /\ first' = IF first = "none" THEN bound' ELSE first
    /\ UNCHANGED <<enabled, request, routed, signer, started>>

Browse ==
    /\ request' \in Requests
    /\ routed' = (enabled /\ request' \in Reads)
    /\ UNCHANGED <<enabled, bound, first, signer, started>>

SignIn ==
    /\ signer' \in SPs \cup {"none"}
    /\ started' = (bound # "none" /\ signer' = bound)
    /\ UNCHANGED <<enabled, bound, first, request, routed>>

Next == Enroll \/ Browse \/ SignIn

TypeOK ==
    /\ enabled \in BOOLEAN /\ routed \in BOOLEAN /\ started \in BOOLEAN
    /\ {bound, first, signer} \subseteq (SPs \cup {"none"})
    /\ request \in Requests
OneBinding == bound = first
ScopedNavigation == routed => (enabled /\ request \in Reads)
EnrolledSigner == started => (first \in SPs /\ signer = first)

\* A host is eligible only when the two inventories bind it uniquely.
Routable(kind, single, active) ==
    enabled /\ single /\ active /\ kind \in {"rest", "http"}
GatewayInventory ==
    \A kind \in {"rest", "http", "ws", "unknown"}, single \in BOOLEAN, active \in BOOLEAN :
        Routable(kind, single, active) =
            (enabled /\ active /\ single /\ (kind = "rest" \/ kind = "http"))
=============================================================================
