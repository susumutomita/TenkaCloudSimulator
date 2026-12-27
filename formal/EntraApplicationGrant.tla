--------------------- MODULE EntraApplicationGrant ---------------------
\* One isolated listener. Each slot denotes a fresh object ID, client ID,
\* principal and secret. A deleted ID cannot be assigned to a new application.
Clients == {"first", "second"}
Actors == {"operator", "application", "unknown"}
Changes == {"create", "provision", "principal", "grant", "password", "remove"}
Kinds == Changes \cup {"initial", "token", "expire", "instantiate", "discard", "read", "verify", "write"}
Proofs == {"matched", "wrong-client", "wrong-secret", "wrong-tenant", "wrong-scope"}

VARIABLES used, apps, principals, grants, passwords, issued, live,
          templates, \* created from a template; the mark outlives the object
          checked, written, last
directory == <<used, apps, principals, grants, passwords, issued, live, templates>>
vars == <<directory, checked, written, last>>

Receipt(op, caller, id, private, valid) ==
    [kind |-> op, actor |-> caller, client |-> id, trusted |-> private, proof |-> valid]

Init ==
    /\ used = {} /\ apps = {} /\ principals = {} /\ grants = {}
    /\ passwords = {} /\ issued = {} /\ live = {} /\ templates = {}
    /\ checked = {} /\ written = {}
    /\ last = Receipt("initial", "unknown", "first", TRUE, FALSE)

LocalRequest(private) == private
CanManage(actor) == actor = "operator"
HasPrincipal(c) == c \in principals
CorrectAssignment(bound) == bound
ReadGranted(c) == c \in grants
HasPassword(c) == c \in passwords
ClientProof(proof) == proof = "matched"
CurrentToken(c) == c \in live
\* Only the second client represents an explicit read/write grant.
TemplateAllowed(c) == c = "second"
DiscardAllowed(c) == c = "second"
Discardable(c) == c \in templates /\ c \notin (grants \cup passwords)
ExactObject(c, target, same) == c = target /\ same
CheckedBeforeWrite(c) == c \in checked
CanPublish(ready) == ready

\* Only the directory operator can create credentials or assign Graph permissions.
\* bound abstracts the principal ID, Graph resource ID and exact app role.
Manage(c, actor, private) ==
    /\ CanManage(actor)
    /\ UNCHANGED <<written, templates>>
    /\ \/ /\ c \notin used
          /\ used' = used \cup {c} /\ apps' = apps \cup {c}
          /\ UNCHANGED <<principals, grants, passwords, issued, live, checked>>
          /\ last' = Receipt("create", actor, c, private, TRUE)
       \/ /\ c \in apps \ principals
          /\ principals' = principals \cup {c}
          /\ UNCHANGED <<used, apps, grants, passwords, issued, live, checked>>
          /\ last' = Receipt("principal", actor, c, private, TRUE)
       \/ \E bound \in BOOLEAN :
          /\ HasPrincipal(c) /\ c \notin grants /\ CorrectAssignment(bound)
          /\ grants' = grants \cup {c}
          /\ UNCHANGED <<used, apps, principals, passwords, issued, live, checked>>
          /\ last' = Receipt("grant", actor, c, private, bound)
       \/ /\ c \in apps \ passwords
          /\ passwords' = passwords \cup {c}
          /\ UNCHANGED <<used, apps, principals, grants, issued, live, checked>>
          /\ last' = Receipt("password", actor, c, private, TRUE)
       \/ /\ c \in apps
          /\ apps' = apps \ {c} /\ principals' = principals \ {c}
          /\ grants' = grants \ {c} /\ passwords' = passwords \ {c}
          /\ issued' = issued \ {c} /\ live' = live \ {c}
          /\ checked' = checked \ {c} /\ UNCHANGED used
          /\ last' = Receipt("remove", actor, c, private,
                             apps' = apps \ {c} /\ live' = live \ {c})

\* The operator can use a template too. A reader can face the result.
Provision(c, actor, private) ==
    /\ CanManage(actor) /\ c \notin used
    /\ used' = used \cup {c} /\ apps' = apps \cup {c}
    /\ principals' = principals \cup {c} /\ templates' = templates \cup {c}
    /\ UNCHANGED <<grants, passwords, issued, live, checked, written>>
    /\ last' = Receipt("provision", actor, c, private, TRUE)

\* One representative token per application. Expiry retires its authority.
Issue(c, proof, private) ==
    /\ c \in principals /\ ReadGranted(c) /\ HasPassword(c) /\ ClientProof(proof)
    /\ issued' = issued \cup {c} /\ live' = live \cup {c}
    /\ last' = Receipt("token", "application", c, private, proof = "matched")
    /\ UNCHANGED <<used, apps, principals, grants, passwords, templates, checked, written>>

Expire(c) ==
    /\ c \in live /\ live' = live \ {c}
    /\ last' = Receipt("expire", "unknown", c, TRUE, TRUE)
    /\ UNCHANGED <<used, apps, principals, grants, passwords, issued, templates, checked, written>>

\* Represent the application path. A template never grants credentials or
\* permissions.
Instantiate(c, target, private) ==
    /\ CurrentToken(c) /\ TemplateAllowed(c)
    /\ target \notin used
    /\ used' = used \cup {target} /\ apps' = apps \cup {target}
    /\ principals' = principals \cup {target}
    /\ templates' = templates \cup {target}
    /\ UNCHANGED <<grants, passwords, issued, live, checked, written>>
    /\ last' = Receipt("instantiate", "application", c, private,
                       target \in (apps' \cap principals') /\
                       target \notin (grants' \cup passwords'))

\* An application removes what a template created, until the operator gives it
\* credentials or permissions.
Discard(c, target, private) ==
    /\ CurrentToken(c) /\ DiscardAllowed(c)
    /\ target \in apps /\ Discardable(target)
    /\ apps' = apps \ {target} /\ principals' = principals \ {target}
    /\ grants' = grants \ {target} /\ passwords' = passwords \ {target}
    /\ issued' = issued \ {target} /\ live' = live \ {target}
    /\ checked' = checked \ {target} /\ UNCHANGED <<used, templates, written>>
    /\ last' = Receipt("discard", "application", c, private,
                       /\ target \in templates /\ target \notin (grants \cup passwords)
                       /\ <<apps', principals'>> = <<apps \ {target}, principals \ {target}>>)

\* Application.Read.All permits directory reads, including reads of peers.
\* Only the registration read-back must match the newly created object.
Read(c, actor, private) ==
    /\ (actor = "operator" \/ (actor = "application" /\ CurrentToken(c)))
    /\ last' = Receipt("read", actor, c, private, TRUE)
    /\ UNCHANGED <<directory, checked, written>>

Verify(c, target, same, private) ==
    /\ CurrentToken(c) /\ target \in apps /\ ExactObject(c, target, same)
    /\ checked' = checked \cup {c}
    /\ last' = Receipt("verify", "application", c, private, c = target /\ same)
    /\ UNCHANGED <<directory, written>>

\* ready abstracts a live request and successful exclusive private output.
\* Deleting a registration revokes access, but need not remove a past file.
Publish(c, ready) ==
    /\ c \in passwords /\ c \notin written
    /\ CheckedBeforeWrite(c) /\ CanPublish(ready)
    /\ written' = written \cup {c}
    /\ last' = Receipt("write", "operator", c, TRUE, ready)
    /\ UNCHANGED <<directory, checked>>

Next ==
    \E c \in Clients :
        \/ Expire(c)
        \/ \E ready \in BOOLEAN : Publish(c, ready)
        \/ \E private \in BOOLEAN :
            /\ LocalRequest(private)
            /\ \/ \E actor \in Actors : Manage(c, actor, private) \/ Provision(c, actor, private) \/ Read(c, actor, private)
               \/ \E proof \in Proofs : Issue(c, proof, private)
               \/ \E target \in Clients : Instantiate(c, target, private) \/ Discard(c, target, private)
               \/ \E target \in Clients, same \in BOOLEAN : Verify(c, target, same, private)

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ used \subseteq Clients /\ apps \subseteq used
    /\ principals \subseteq apps /\ passwords \subseteq apps
    /\ grants \subseteq Clients /\ issued \subseteq Clients /\ live \subseteq Clients
    /\ checked \subseteq Clients /\ written \subseteq used /\ templates \subseteq used
    /\ last \in [kind: Kinds, actor: Actors, client: Clients, trusted: BOOLEAN, proof: BOOLEAN]
LocalDirectoryOnly == last.trusted
OperatorOnlyChanges == last.kind \in Changes => last.actor = "operator"
BoundReaderGrant ==
    /\ grants \subseteq principals
    /\ last.kind = "grant" => last.proof
GrantBeforeToken == last.kind = "token" => last.client \in grants
ClientCredentialsRequired ==
    last.kind = "token" => last.client \in passwords /\ last.proof
RemovalRevokes ==
    /\ live \subseteq issued /\ issued \subseteq apps /\ checked \subseteq apps
    /\ last.kind = "remove" => last.client \notin apps /\ last.proof
ReadAuthority ==
    last.kind \in {"read", "verify"} =>
        last.actor = "operator" \/
          (last.actor = "application" /\ last.client \in live \cap grants \cap passwords)
TemplateAuthority ==
    last.kind = "instantiate" =>
        last.actor = "application" /\ last.client = "second" /\
        last.client \in (live \cap grants \cap passwords) /\ last.proof
DiscardAuthority ==
    last.kind = "discard" =>
        last.actor = "application" /\ last.client = "second" /\
        last.client \in (live \cap grants \cap passwords) /\ last.proof
ExactReadback == last.kind = "verify" => last.proof
VerifiedBeforeOutput ==
    last.kind = "write" => last.client \in checked /\ last.proof

\* Reads of users, of the organization and of a user's assignments, invitations
\* and operations on groups need one consent each. Authorization is evaluated on the issuing listener and the
\* permissions captured at token issuance (held). Later consent cannot upgrade
\* an older token.
Resources == {"users", "organization", "assignments", "invitations", "groups"}
ConsentFor(resource) == resource
CanReadTenant(c, same, resource, held) ==
    same /\ ConsentFor(resource) \in held /\ c \in live
UserReadAuthority ==
    \A c \in Clients, local \in BOOLEAN, resource \in Resources, held \in SUBSET Resources :
        CanReadTenant(c, local, resource, held) =>
            local /\ resource \in held /\ c \in (apps \cap issued \cap live \cap grants)
=========================================================================
