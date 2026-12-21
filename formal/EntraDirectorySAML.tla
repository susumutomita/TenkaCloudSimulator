---------------------- MODULE EntraDirectorySAML ----------------------
\* One enrolled resource and one synthetic user. Each actor denotes a
\* current scoped client. Only the operator can provision those clients.
Actors == {"reader", "writer", "assigner", "operator"}
VARIABLES configured, assigned, pending, keyState, last
vars == <<configured, assigned, pending, keyState, last>>
Record(op, actor, good) == [kind |-> op, actor |-> actor, valid |-> good]
Init ==
    /\ configured = FALSE /\ assigned = FALSE /\ pending = FALSE /\ keyState = "none"
    /\ last = Record("init", "operator", TRUE)
CanPatch(c) == c \in {"writer", "operator"}
CanAssign(c) == c \in {"assigner", "operator"}
ExactBinding(matches) == matches
CurrentOwner(current) == current
CheckAssignment == assigned
CheckConfiguration == configured
CanIssue(actor) == actor \in {"operator", "writer"}
SelectedPin == keyState = "selected"
PrivateEnrollment(owner, local) == owner = "operator" /\ local
CanLink(writeApp,readPolicy) == writeApp /\ readPolicy
CanMap(safe) == safe
CanRename(c) == c \in {"writer", "operator"}
ReceiptMatches(sameTenant, samePair, unique) == sameTenant /\ samePair /\ unique
Next ==
    \/ \E actor \in Actors :
        /\ CanRename(actor)
        /\ UNCHANGED <<configured, assigned, pending, keyState>>
        /\ last' = Record("rename", actor, TRUE)
    \/ \E sameTenant, samePair, unique \in BOOLEAN :
        /\ ReceiptMatches(sameTenant, samePair, unique)
        /\ UNCHANGED <<configured, assigned, pending, keyState>>
        /\ last' = Record("receipt", "operator", sameTenant /\ samePair /\ unique)
    \/ \E writeApp, readPolicy, safe \in BOOLEAN :
        /\ CanLink(writeApp,readPolicy) /\ CanMap(safe)
        /\ UNCHANGED <<configured,assigned,pending,keyState>>
        /\ last' = Record("link", IF writeApp /\ readPolicy THEN "writer" ELSE "reader", safe)
    \/ \E actor \in Actors :
        /\ CanIssue(actor)
        /\ keyState' = "issued"
        /\ keyState = "none"
        /\ UNCHANGED <<configured,assigned,pending>>
        /\ last' = Record("issue",actor,TRUE)
    \/ \E actor \in Actors :
        /\ CanIssue(actor) /\ keyState = "issued"
        /\ keyState' = "selected"
        /\ UNCHANGED <<configured,assigned,pending>>
        /\ last' = Record("select",actor,TRUE)
    \/ /\ keyState = "selected" /\ keyState' = "retired"
       /\ UNCHANGED <<configured,assigned,pending>>
       /\ last' = Record("retire","operator",TRUE)
    \/ \E actor \in Actors :
        /\ CanPatch(actor)
        /\ configured' = TRUE
        /\ UNCHANGED <<assigned,pending,keyState>>
        /\ last' = Record("patch", actor, TRUE)
    \/ \E actor \in Actors, matches \in BOOLEAN :
        /\ CanAssign(actor) /\ ExactBinding(matches)
        /\ assigned' = ~assigned
        /\ UNCHANGED <<configured,pending,keyState>>
        /\ last' = Record("assignment", actor, matches)
    \/ \E owner \in Actors, local \in BOOLEAN :
        /\ PrivateEnrollment(owner, local)
        /\ ~pending /\ pending' = TRUE
        /\ UNCHANGED <<configured,assigned,keyState>>
        /\ last' = Record("begin", owner, local)
    \/ \E current \in BOOLEAN :
        /\ pending /\ pending' = FALSE
        /\ UNCHANGED <<assigned,configured,keyState>>
        /\ last' = IF SelectedPin /\ CheckAssignment /\ CheckConfiguration /\ CurrentOwner(current)
                   THEN Record("sign", "reader", current)
                   ELSE Record("deny", "reader", TRUE)
    \/ /\ pending' = FALSE /\ keyState' = "none"
       /\ UNCHANGED <<assigned,configured>>
       /\ last' = Record("reopen", "operator", TRUE)
Spec == Init /\ [][Next]_vars
TypeOK ==
    /\ keyState \in {"none","issued","selected","retired"}
    /\ configured \in BOOLEAN /\ assigned \in BOOLEAN /\ pending \in BOOLEAN
    /\ last.actor \in Actors /\ last.valid \in BOOLEAN
TrustedEnrollment == last.kind = "begin" => (last.actor = "operator" /\ last.valid)
PatchAuthority == last.kind = "patch" => last.actor \in {"writer", "operator"}
RenameAuthority == last.kind = "rename" => last.actor \in {"writer", "operator"}
ReceiptIdentity == last.kind = "receipt" => last.valid
AssignmentAuthority == last.kind = "assignment" => last.actor \in {"assigner", "operator"}
ResourceBinding == last.kind = "assignment" => last.valid
SignCurrent == last.kind = "sign" => last.valid
SignAssigned == last.kind = "sign" => assigned
SignConfigured == last.kind = "sign" => configured
SigningAuthority == last.kind \in {"issue","select"} => last.actor \in {"operator","writer"}
PolicyAuthority == last.kind = "link" => last.actor = "writer"
PolicyProjection == last.kind = "link" => last.valid
ActivePin == last.kind = "sign" => keyState = "selected"
=======================================================================
