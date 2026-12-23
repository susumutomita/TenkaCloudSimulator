---------------------- MODULE LocalBrowserAdmission ----------------------
\* Browser decisions and SP enrollment are independent. An authorization
\* redirect does not establish a session at the synthetic identity provider.
\* "signin" is the separate option of the federated sign-in. Without it nothing
\* answers the logout of a pool domain.
VARIABLES enabled, signin, bound, first, request, routed, signer, started
SPs == {"a", "b"}
Reads == {"apiGet", "apiOptions", "discovery", "authorize"}
Authenticated == {"pkcePost", "boundApiGet", "boundApiDelete", "boundApiPost", "boundApiPut", "boundApiPatch"}
Requests == Authenticated \cup Reads \cup {"unknownHost", "offsiteReturn", "credentials", "write", "logout"}

Init ==
    /\ enabled \in BOOLEAN /\ signin \in BOOLEAN
    /\ bound = "none" /\ first = "none"
    /\ request = "write" /\ routed = FALSE
    /\ signer = "none" /\ started = FALSE

Enroll ==
    /\ bound = "none"
    /\ bound' \in SPs
    /\ first' = IF first = "none" THEN bound' ELSE first
    /\ UNCHANGED <<enabled, signin, request, routed, signer, started>>

Browse ==
    /\ request' \in Requests
    /\ routed' = ((enabled /\ request' \in Reads) \/ (enabled /\ request' \in Authenticated)
                \/ (enabled /\ signin /\ request' = "logout"))
    /\ UNCHANGED <<enabled, signin, bound, first, signer, started>>

SignIn ==
    /\ signer' \in SPs \cup {"none"}
    /\ started' = (bound # "none" /\ signer' = bound)
    /\ UNCHANGED <<enabled, signin, bound, first, request, routed>>

Next == Enroll \/ Browse \/ SignIn

TypeOK ==
    /\ {enabled, signin} \subseteq BOOLEAN /\ routed \in BOOLEAN /\ started \in BOOLEAN
    /\ {bound, first, signer} \subseteq (SPs \cup {"none"})
    /\ request \in Requests
OneBinding == bound = first
ScopedNavigation == routed => (enabled /\ (request \in (Reads \cup Authenticated) \/ (signin /\ request = "logout")))
EnrolledSigner == started => (first \in SPs /\ signer = first)

\* A host is eligible only when the two inventories bind it uniquely.
Routable(kind, single, active) ==
    enabled /\ single /\ active /\ kind \in {"rest", "http"}
GatewayInventory ==
    \A kind \in {"rest", "http", "ws", "unknown"}, single \in BOOLEAN, active \in BOOLEAN :
        Routable(kind, single, active) =
            (enabled /\ active /\ single /\ (kind = "rest" \/ kind = "http"))

\* Authenticated classes above are admitted only on this transport predicate.
\* A successful exchange does not grant application permissions.
\* An API request without a body needs no media type.
Carries(kind, body) ==
    IF kind \in {"GET", "DELETE"} THEN body = "none"
    ELSE kind \in {"POST", "PUT", "PATCH"} /\ body \in {"none", "json"}
Relay(kind, body, registered, publicPKCE, issued, current, sameViewer) ==
    enabled /\ registered /\ sameViewer /\
    IF kind = "exchange" THEN publicPKCE /\ body = "form"
    ELSE Carries(kind, body) /\ issued /\ current
WithoutBody == {<<m, "none">> : m \in {"GET", "DELETE", "POST", "PUT", "PATCH"}}
WithJSON == {<<"PATCH", "json">>, <<"POST", "json">>, <<"PUT", "json">>}
CredentialAdmission ==
    \A k \in {"exchange", "GET", "DELETE", "POST", "PUT", "PATCH", "other"}, b \in {"none", "json", "form", "other"},
       reg, pkce, local, fresh, viewer \in BOOLEAN :
        Relay(k, b, reg, pkce, local, fresh, viewer) =
            (enabled /\ reg /\ viewer /\
             ((<<k, b>> = <<"exchange", "form">> /\ pkce) \/ (<<k, b>> \in (WithoutBody \cup WithJSON) /\ fresh /\ local)))
=============================================================================
