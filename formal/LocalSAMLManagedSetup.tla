-------------------------- MODULE LocalSAMLManagedSetup ----------------------
EXTENDS Naturals

\* Managed launcher only; the pre-enrolled demo is outside this mode.
\* Each admission value is an already-normalized predicate, not real TLS,
\* SigV4, SAML, SQLite, filesystem races, or browser/session verification.
CONSTANT Steps, None
VARIABLE s
Modes == {"none","ordinary","demo","managed"}
Phases == {"idle","other","boot","ready","closed"}
Listeners == {"manager","hosted","entra"}
Resources == {"state","ca","oneTimeCode"}
Public == {"managementUrl","issuer","userPoolId","clientId","clientName","callbackUrl",
           "identityProvider","scope","spMetadataUrl","entraMetadataUrl","attributeMapping"}
Private == {"operatorToken","loginCode","privatePath","signingKey"}
Proofs == {"exact","privateFilesAbsent","overlappingListeners","wrongCallback",
           "unconfirmedDormantClient","metadataUnavailable"}
ClientIDs == {"none","original","other"}
Ops == {"Register","Resave","Attach","Describe"}
Roles == {"manager","hosted","entra"}
Actors == {"operatorSigned","browserCode","unsigned"}
R == [op : Ops, role : Roles, actor : Actors, direct : BOOLEAN, tls : BOOLEAN,
      inPool : BOOLEAN, grant : BOOLEAN, id : ClientIDs, identical : BOOLEAN]
Request(op) == [op |-> op, role |-> "manager", actor |-> "operatorSigned",
                direct |-> TRUE, tls |-> TRUE, inPool |-> TRUE, grant |-> TRUE,
                id |-> "original", identical |-> TRUE]
Inputs ==
  LET r == Request("Register")
      a == Request("Attach")
      u == Request("Resave")
  IN {Request(op) : op \in Ops}
     \cup {[a EXCEPT !.id = "other"], [a EXCEPT !.identical = FALSE],
            [u EXCEPT !.identical = FALSE], [u EXCEPT !.grant = FALSE]}
     \cup {[r EXCEPT !.role = h] : h \in Roles}
     \cup {[r EXCEPT !.actor = p] : p \in Actors}
     \cup {[r EXCEPT !.direct = FALSE], [r EXCEPT !.tls = FALSE],
            [r EXCEPT !.inPool = FALSE], [r EXCEPT !.grant = FALSE]}

Init ==
  s = [step |-> 0, mode |-> "none", phase |-> "idle", verified |-> None, listeners |-> {},
       elements |-> {}, published |-> {}, contact |-> FALSE, ownerToken |-> TRUE,
       provider |-> FALSE, clientId |-> "none", bound |-> FALSE, registered |-> FALSE,
       attached |-> FALSE, pending |-> FALSE, last |-> None]

Choose(mode) ==
  /\ s.phase = "idle"
  /\ s' = [s EXCEPT !.step = @+1, !.mode = mode,
                    !.phase = IF mode = "managed" THEN "boot" ELSE "other"]

Publish(proof) ==
  /\ s.phase = "boot" /\ proof = "exact"
  /\ s' = [s EXCEPT !.step = @+1, !.phase = "ready", !.verified = proof,
                    !.listeners = Listeners, !.elements = Resources,
                    !.published = Public, !.clientId = "original"]

SignedNative(r) ==
  r.role = "manager" /\ r.actor = "operatorSigned" /\ r.direct /\ r.tls /\ r.inPool /\ r.grant

CanExecute(r) ==
  CASE r.op = "Register" -> ~s.provider
    [] r.op = "Resave" -> s.provider /\ r.identical
    [] r.op = "Attach" -> s.provider /\ ~s.bound /\ r.id = "original" /\ r.identical
    [] OTHER -> r.id = "original"

Manage(r) ==
  /\ s.phase = "ready"
  /\ LET admitted == SignedNative(r)
         ok == admitted /\ CanExecute(r)
         setting == ok /\ r.op = "Register"
         attach == ok /\ r.op = "Attach"
     IN s' = [s EXCEPT !.step = @+1, !.provider = @ \/ setting,
                       !.registered = @ \/ setting, !.attached = @ \/ attach,
                       !.bound = @ \/ attach,
                       !.last = [request |-> r, admitted |-> admitted, ok |-> ok,
                                 beforeProvider |-> s.provider, beforeBound |-> s.bound,
                                 beforeClient |-> s.clientId, beforePending |-> s.pending,
                                 projection |-> IF ok /\ r.op = "Describe" THEN s.clientId ELSE "none"]]

Authorize ==
  /\ s.phase = "ready" /\ s.bound
  /\ s' = [s EXCEPT !.step = @+1, !.pending = TRUE, !.last = None]

Retire ==
  /\ s.phase \in {"boot","ready"}
  /\ s' = [s EXCEPT !.step = @+1, !.phase = "closed", !.verified = None, !.listeners = {},
                    !.elements = {}, !.published = {}, !.clientId = "none", !.provider = FALSE,
                    !.bound = FALSE, !.registered = FALSE, !.attached = FALSE, !.pending = FALSE, !.last = None]

Next ==
  /\ s.step < Steps
  /\ ((\E m \in Modes \ {"none"} : Choose(m))
      \/ (\E p \in Proofs : Publish(p)) \/ (\E r \in Inputs : Manage(r))
      \/ Authorize \/ Retire \/ UNCHANGED s)

TypeOK ==
  /\ s.step \in 0..Steps /\ s.mode \in Modes /\ s.phase \in Phases /\ s.verified \in Proofs \cup {None}
  /\ s.listeners \subseteq Listeners /\ s.elements \subseteq Resources
  /\ s.published \subseteq Public \cup Private /\ s.clientId \in ClientIDs
  /\ \A flag \in {s.contact,s.ownerToken,s.provider,s.bound,s.registered,s.attached,s.pending} : flag \in BOOLEAN
  /\ s.last \in {None} \cup [request : R, admitted : BOOLEAN, ok : BOOLEAN, beforeProvider : BOOLEAN,
                             beforeBound : BOOLEAN, beforeClient : ClientIDs, beforePending : BOOLEAN,
                             projection : ClientIDs]

ExplicitManagedOnly ==
  s.mode # "managed" =>
    s.phase \notin {"boot","ready"} /\ s.listeners = {} /\ s.elements = {} /\ s.published = {}

ReadyFromVerifiedSetup ==
  /\ (s.published # {} => s.phase = "ready")
  /\ (s.phase = "ready" => s.verified = "exact" /\ s.listeners = Listeners /\
                            s.elements = Resources /\ Public \subseteq s.published)
  /\ ~s.contact

PrivateDescriptor == s.published \cap Private = {}

SeparateManagementAuthority == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.request
  IN w.admitted = (r.actor = "operatorSigned" /\ r.role = "manager" /\
                  r.direct /\ r.tls /\ r.grant /\ r.inPool)

NativeActionFrame == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.request
      expected == w.admitted /\
                  (CASE r.op = "Register" -> ~w.beforeProvider
                     [] r.op = "Resave" -> w.beforeProvider /\ r.identical
                     [] r.op = "Attach" -> r.id = w.beforeClient /\ w.beforeProvider /\
                                            ~w.beforeBound /\ r.identical
                     [] OTHER -> r.id = w.beforeClient)
  IN /\ w.ok = expected
     /\ s.clientId = w.beforeClient /\ s.pending = w.beforePending
     /\ s.provider = (w.beforeProvider \/ (w.ok /\ r.op = "Register"))
     /\ s.bound = (w.beforeBound \/ (w.ok /\ r.op = "Attach"))
     /\ w.projection = (IF w.ok /\ r.op = "Describe" THEN w.beforeClient ELSE "none")

OriginalClientRequiresAttachment ==
  s.phase = "ready" =>
    s.clientId = "original" /\ s.provider = s.registered /\
    s.bound = s.attached /\ (s.attached => s.registered)

HostedRequiresAttached ==
  s.pending => s.phase = "ready" /\ s.attached /\ s.provider /\ s.clientId = "original"

CleanupOnlyOwnedRun ==
  /\ s.ownerToken
  /\ (s.phase = "closed" => s.listeners = {} /\ s.elements = {} /\ s.published = {} /\
                             ~s.pending /\ ~s.provider /\ ~s.bound /\ s.clientId = "none")
=============================================================================
