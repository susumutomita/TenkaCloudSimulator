---------------------- MODULE DelegatedRoleRouting ----------------------
\* One listener, one pinned issuer. The two token labels identify the
\* issuer's two distinct (key, session) pairs. A third pair was never issued.
Roles == {"first", "second"}
Labels == Roles \cup {"other"}
Modes == {"enabled", "wildcard", "nativeSTS", "nativeIAM", "untrusted"}
Origins == {"none", "issuerSTS", "foreign", "otherAction", "failure", "malformed", "invalidLifetime"}
Services == {"object", "json", "native"}
Faults == {"none", "plaintext", "foreignHost", "unsignedBinding", "invalidProtocol",
           "scopeMismatch", "cookie", "simulatorSelector", "reservedExtension"}
Requests == [key : Labels, session : Labels, service : Services, fault : Faults]
Results == {"accepted", "invalidSignature", "deniedIAM", "redirect", "wrongCA", "unreachable"}
IssuerReplies == {"accepted", "invalidSignature", "deniedIAM"}

VARIABLES mode, known, expired, origin, phase, submitted, wire, verifier, result, success
registry == <<mode, known, expired, origin>>
vars == <<registry, phase, submitted, wire, verifier, result, success>>

NoRequest == [key |-> "other", session |-> "other", service |-> "native", fault |-> "none"]
NoWire == [destination |-> "none", signer |-> "none", payload |-> NoRequest, native |-> FALSE]

Init ==
    /\ mode \in Modes /\ known = {} /\ expired = {} /\ origin = "none"
    /\ phase = "ready" /\ submitted = NoRequest /\ wire = NoWire
    /\ result = "none" /\ verifier = "none" /\ success = FALSE

ExplicitOptIn == mode # "wildcard"
PinnedOwners == mode \in {"enabled", "wildcard"}
EligibleResponse(source) == source = "issuerSTS"

\* Only a successful AssumeRole response from the configured local STS
\* with a valid non-native grant and bounded lifetime can enter the cache.
Remember(role, source) ==
    /\ ExplicitOptIn /\ PinnedOwners /\ EligibleResponse(source)
    /\ role \notin known
    /\ known' = known \cup {role} /\ origin' = source
    /\ UNCHANGED <<mode, expired, phase, submitted, wire, verifier, result, success>>

Expire(role) ==
    /\ role \in known \ expired
    /\ expired' = expired \cup {role}
    /\ UNCHANGED <<mode, known, origin, phase, submitted, wire, verifier, result, success>>

Recorded(r) == r.key \in known
Paired(r) == r.key = r.session
Fresh(r) == r.key \notin expired
LoopbackTLS(r) == r.fault \notin {"plaintext", "foreignHost"}
SignedBinding(r) == r.fault # "unsignedBinding"
Delegated(r) == r.service \in {"object", "json"}
ProtocolMatches(r) == r.fault \notin {"invalidProtocol", "scopeMismatch"}
NoControls(r) == r.fault \notin {"cookie", "simulatorSelector"}
OrdinaryResource(r) == r.fault # "reservedExtension"

\* Structural admission keeps the SDK signature for the issuer to verify.
Admit(r) ==
    /\ ExplicitOptIn /\ PinnedOwners /\ Recorded(r) /\ Paired(r) /\ Fresh(r)
    /\ LoopbackTLS(r) /\ SignedBinding(r) /\ Delegated(r)
    /\ ProtocolMatches(r) /\ NoControls(r) /\ OrdinaryResource(r)

Send(r) == [destination |-> "pinnedTLS", signer |-> "original", payload |-> r, native |-> FALSE]
Route(r) ==
    /\ submitted' = r
    /\ phase' = IF Admit(r) THEN "sent" ELSE "refused"
    /\ wire' = IF Admit(r) THEN Send(r) ELSE NoWire
    /\ UNCHANGED <<registry, result, verifier, success>>

\* Signature and IAM decisions are symbolic responses from the TLS issuer.
\* A failed handshake, transport failure or redirect has no trusted verdict.
Decider(reply) == IF reply \in IssuerReplies THEN "issuer" ELSE "none"
Succeeded(reply) == reply = "accepted"
Receive(reply) ==
    /\ phase' = "complete" /\ result' = reply
    /\ verifier' = Decider(reply) /\ success' = Succeeded(reply)
    /\ UNCHANGED <<registry, submitted, wire>>

Next ==
    \/ /\ phase = "ready"
       /\ \/ \E role \in Roles, source \in Origins : Remember(role, source)
          \/ \E role \in Roles : Expire(role)
          \/ \E r \in Requests : Route(r)
    \/ /\ phase = "sent" /\ \E reply \in Results : Receive(reply)
    \/ /\ phase \in {"refused", "complete"} /\ UNCHANGED vars
Spec == Init /\ [][Next]_vars

Sent == phase \in {"sent", "complete"}
TypeOK ==
    /\ mode \in Modes /\ known \subseteq Roles /\ expired \subseteq known /\ origin \in Origins
    /\ phase \in {"ready", "sent", "refused", "complete"} /\ submitted \in Requests
    /\ wire \in [destination : {"none", "pinnedTLS", "other"}, signer : {"none", "original", "operator"},
                 payload : Requests, native : BOOLEAN]
    /\ result \in Results \cup {"none"} /\ verifier \in {"none", "issuer", "router"}
    /\ success \in BOOLEAN
ExplicitIssuer == (known # {} \/ Sent) => mode = "enabled"
OnlyIssuedGrants == known # {} => origin = "issuerSTS"
ExactLiveGrant ==
    Sent => submitted.key \in known \ expired /\ submitted.session = submitted.key
LocalSignedRequest ==
    Sent => submitted.fault \notin {"plaintext", "foreignHost", "unsignedBinding"}
ServiceBoundary ==
    Sent => submitted.service \in {"object", "json"}
            /\ submitted.fault \notin {"scopeMismatch", "invalidProtocol", "reservedExtension"}
NoBrowserControls == Sent => submitted.fault \notin {"cookie", "simulatorSelector"}
OriginalIdentity ==
    Sent => wire.signer = "original" /\ wire.payload = submitted
PinnedDestination == Sent => wire.destination = "pinnedTLS"
NoNativePrincipal == ~wire.native
NoFallback ==
    /\ (~Sent => wire = NoWire)
    /\ (phase # "complete" => ~success /\ verifier = "none")
IssuerDecides ==
    phase = "complete" =>
       /\ verifier = (IF result \in {"accepted", "invalidSignature", "deniedIAM"} THEN "issuer" ELSE "none")
       /\ (success <=> result = "accepted")
=========================================================================
