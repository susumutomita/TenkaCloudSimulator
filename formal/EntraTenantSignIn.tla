---------------------- MODULE EntraTenantSignIn ----------------------
EXTENDS Integers
\* Every enterprise application of one synthetic directory signs in through one
\* issuer. Graph clients change the settings while a sign-in form is open.
Apps == {"first", "second"}
Replies == {"r1", "r2"}
Clients == {"reader", "writer", "assigner"}
\* Enough for a code that is neither the first nor the last one of an open form.
MaxCode == 3
VARIABLES holder, replies, assigned, selected, code, form, last,
          prior \* the current code and the form before the latest step
vars == <<holder, replies, assigned, selected, code, form, last, prior>>
settings == <<holder, replies, assigned, selected>>
None == [app |-> "none", to |-> "none", from |-> 0]
Record(kind, actor, app, to, key, used, good) ==
    [kind |-> kind, actor |-> actor, app |-> app, to |-> to, key |-> key, used |-> used, valid |-> good]
Init ==
    /\ holder = "none" /\ replies = [a \in Apps |-> {}] /\ assigned = {} /\ selected = {}
    /\ code = 0 /\ form = None /\ prior = [code |-> 0, form |-> None]
    /\ last = Record("init", "writer", "none", "none", "none", 0, TRUE)
Toggle(set, item) == IF item \in set THEN set \ {item} ELSE set \cup {item}
CanConfigure(c) == c = "writer"
CanAssign(c) == c = "assigner"
\* One identifier URI is enough: a request names it, and one application holds it.
FreeIdentifier(app) == holder \in {"none", app}
KnownReply(app, to) == to \in replies[app]
SameHolder == holder = form.app
SameReply == form.to \in replies[form.app]
UserAssigned == form.app \in assigned
CertificateSelected == form.app \in selected
SigningKey(app) == app
Accepts(used) == used >= form.from
NextCode(used) == code + 1
Settings ==
    \/ \E c \in Clients, app \in Apps :
        /\ CanConfigure(c) /\ FreeIdentifier(app)
        /\ holder' = app
        /\ UNCHANGED <<replies, assigned, selected>>
        /\ last' = Record("identify", c, app, "none", "none", 0, holder \in {"none", app})
    \/ \E c \in Clients :
        /\ CanConfigure(c)
        /\ holder' = "none"
        /\ UNCHANGED <<replies, assigned, selected>>
        /\ last' = Record("release", c, "none", "none", "none", 0, TRUE)
    \/ \E c \in Clients, app \in Apps, to \in Replies :
        /\ CanConfigure(c)
        /\ replies' = [replies EXCEPT ![app] = Toggle(@, to)]
        /\ UNCHANGED <<holder, assigned, selected>>
        /\ last' = Record("reply", c, app, to, "none", 0, TRUE)
    \/ \E c \in Clients, app \in Apps :
        /\ CanConfigure(c)
        /\ selected' = Toggle(selected, app)
        /\ UNCHANGED <<holder, replies, assigned>>
        /\ last' = Record("certificate", c, app, "none", "none", 0, TRUE)
    \/ \E c \in Clients, app \in Apps :
        /\ CanAssign(c)
        /\ assigned' = Toggle(assigned, app)
        /\ UNCHANGED <<holder, replies, selected>>
        /\ last' = Record("assign", c, app, "none", "none", 0, TRUE)
Step ==
    \/ Settings /\ UNCHANGED <<code, form>>
    \* A request that names the identifier and a reply URL opens a form.
    \/ \E to \in Replies :
        /\ form = None /\ holder # "none" /\ KnownReply(holder, to) /\ holder \in selected
        /\ form' = [app |-> holder, to |-> to, from |-> code]
        /\ last' = Record("open", "reader", holder, to, "none", 0, TRUE)
        /\ UNCHANGED <<settings, code>>
    \* A parallel sign-in used the current code.
    \/ /\ code < MaxCode /\ code' = NextCode(code)
       /\ last' = Record("other", "reader", "none", "none", "none", code, TRUE)
       /\ UNCHANGED <<settings, form>>
    \* The submitted code ends the form, whatever the decision is.
    \/ \E used \in 0..code :
        /\ form # None /\ code < MaxCode /\ Accepts(used)
        /\ form' = None /\ code' = NextCode(used)
        /\ last' = IF SameHolder /\ SameReply /\ UserAssigned /\ CertificateSelected
                   THEN Record("sign", "reader", form.app, form.to, SigningKey(form.app), used, used >= form.from)
                   ELSE Record("deny", "reader", form.app, form.to, "none", used, used >= form.from)
        /\ UNCHANGED settings
    \* A code from before the form was opened leaves the form open.
    \/ \E used \in 0..code :
        /\ form # None /\ ~Accepts(used)
        /\ last' = Record("retry", "reader", form.app, form.to, "none", used, TRUE)
        /\ UNCHANGED <<settings, code, form>>
    \/ /\ form # None /\ form' = None
       /\ last' = Record("expire", "reader", "none", "none", "none", 0, TRUE)
       /\ UNCHANGED <<settings, code>>
Next == Step /\ prior' = [code |-> code, form |-> form]
Spec == Init /\ [][Next]_vars
Signed == last.kind = "sign"
TypeOK ==
    /\ holder \in Apps \cup {"none"} /\ replies \in [Apps -> SUBSET Replies]
    /\ assigned \subseteq Apps /\ selected \subseteq Apps /\ code \in 0..MaxCode
    /\ form.app \in Apps \cup {"none"} /\ last.actor \in Clients /\ last.valid \in BOOLEAN
ConfigureAuthority == last.kind \in {"identify", "release", "reply", "certificate"} => last.actor = "writer"
AssignAuthority == last.kind = "assign" => last.actor = "assigner"
IdentifierUnique == last.kind = "identify" => last.valid
OpenRegistered ==
    last.kind = "open" =>
        /\ last.app = holder /\ last.to \in replies[last.app] /\ last.app \in selected
        /\ form = [app |-> last.app, to |-> last.to, from |-> code]
SignIdentified == Signed => holder = last.app /\ last.app = prior.form.app
SignRegistered == Signed => last.to = prior.form.to /\ last.to \in replies[last.app]
SignAssigned == Signed => last.app \in assigned
SignSelected == Signed => last.app \in selected
OwnKey == Signed => last.key = last.app
FormConsumed == last.kind \in {"sign", "deny", "expire"} => form = None
\* Only a submitted code and the end of its time change an open form.
FormKept == last.kind \in {"identify", "release", "reply", "certificate", "assign", "other", "retry"} => form = prior.form
CodeAfterOpen == last.kind \in {"sign", "deny"} => last.used >= prior.form.from
\* Each refusal has a reason.
RetryReason == last.kind = "retry" => last.used < prior.form.from
DenyReason ==
    last.kind = "deny" =>
        \/ holder # prior.form.app \/ prior.form.to \notin replies[prior.form.app]
        \/ prior.form.app \notin assigned \/ prior.form.app \notin selected
\* The use of an earlier code replaces the current one too.
CodeReplaced == code = prior.code + (IF last.kind \in {"sign", "deny", "other"} THEN 1 ELSE 0)
=======================================================================
