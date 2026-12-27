-------------------- MODULE SakuraAppRunConsole --------------------
EXTENDS Naturals

\* Context changes remount the view. The revision increases on every read
\* within one mount. Aborting a request need not stop its eventual reply.
VARIABLES context, revision, target, page, pending, event
vars == <<context, revision, target, page, pending, event>>
Targets == {"list", "app"}
Writes == {"register", "create", "patch", "delete"}
Loaded == {"missing", "list", "full", "detail"}
Request(c,v,t,op) == [ctx |-> c, rev |-> v, to |-> t, kind |-> op]
Outstanding == {r \in pending : r.ctx = context /\ r.kind \in Writes}
Idle == [kind |-> "idle"]

Init ==
    /\ context = 0 /\ revision = 0 /\ target = "list" /\ page = "hidden"
    /\ pending = {} /\ event = Idle

Mount ==
    /\ context < 2
    /\ context' = context + 1 /\ revision' = 0 /\ target' = "list"
    /\ \E enabled, valid \in BOOLEAN :
        LET admitted == enabled /\ valid
        IN /\ pending' = IF admitted THEN pending \cup {Request(context',0,"list","read")} ELSE pending
           /\ page' = IF admitted THEN "loading" ELSE "hidden"
           /\ event' = [kind |-> "mount", enabled |-> enabled, valid |-> valid]

RefreshOrNavigate ==
    /\ page # "hidden" /\ Outstanding = {} /\ revision < 2
    /\ target' \in Targets /\ (target' = target \/ target' = "list" \/ page \in {"list","full"})
    /\ revision' = revision + 1 /\ page' = "loading"
    /\ pending' = pending \cup {Request(context,revision',target',"read")}
    /\ event' = Idle /\ UNCHANGED context

\* Missing denotes a 404 from GET user only. A detail reply includes the
\* version and traffic reads. Broken aggregates fail as a single read.
Answers(t) == IF t = "list" THEN {"missing","list","full","error","runtime"}
              ELSE {"detail","wrongID","error","runtime"}
Project(answer) == CASE answer = "error" -> "failed"
                     [] answer = "wrongID" -> "failed"
                     [] answer = "runtime" -> "failed"
                     [] OTHER -> answer
ReadReply(r) ==
    /\ r.kind = "read"
    /\ \E answer \in Answers(r.to) :
        LET current == r.ctx = context /\ r.rev = revision
        IN /\ page' = IF current THEN Project(answer) ELSE page
           /\ event' = [kind |-> "read", answer |-> answer, before |-> page,
                        stale |-> r.ctx # context \/ r.rev # revision]
    /\ pending' = pending \ {r}
    /\ UNCHANGED <<context,revision,target>>

\* One submit action. The confirmation bit compares the typed name with
\* the selected application's exact name. PATCH accepts numeric edits only.
\* A full list permits selection and prohibits another creation.
Submit ==
    /\ Outstanding = {}
    /\ \E op \in Writes, valid \in BOOLEAN :
        /\ CASE op = "register" -> page = "missing"
             [] op = "create" -> page = "list"
             [] op = "patch" -> page = "detail" /\ valid
             [] op = "delete" -> page = "detail" /\ valid
        /\ pending' = pending \cup {Request(context,revision,target,op)}
        /\ event' = [kind |-> "send", op |-> op, valid |-> valid, busy |-> Outstanding # {}]
    /\ UNCHANGED <<context,revision,target,page>>

\* A receipt, including an unknown outcome, never authorizes another
\* write. A successful refresh is required before the next submission.
WriteReply(r) ==
    /\ r.kind \in Writes
    /\ \E ok \in BOOLEAN :
        LET destination == IF r.kind \in {"create","patch"} THEN "app" ELSE "list"
        IN /\ page' = IF r.ctx # context THEN page ELSE IF ok THEN "reload" ELSE "failed"
           /\ target' = IF r.ctx = context /\ ok THEN destination ELSE target
           /\ event' = [kind |-> "write", stale |-> r.ctx # context, ok |-> ok,
                        before |-> page, prior |-> target, op |-> r.kind]
    /\ pending' = pending \ {r}
    /\ UNCHANGED <<context,revision>>

Next == Mount \/ RefreshOrNavigate \/ Submit \/ (\E r \in pending : ReadReply(r) \/ WriteReply(r))
Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ context \in 0..2 /\ revision \in 0..2 /\ target \in Targets
    /\ page \in Loaded \cup {"hidden","loading","failed","reload"}
    /\ pending \subseteq [ctx : 1..2, rev : 0..2, to : Targets, kind : Writes \cup {"read"}]
Capability == event.kind = "mount" =>
    (page = "loading") = (event.enabled /\ event.valid)
CurrentRead == event.kind = "read" => (event.stale => page = event.before)
Projection == event.kind = "read" =>
    (~event.stale => page = IF event.answer \in Loaded THEN event.answer ELSE "failed")
OneAtATime == event.kind = "send" => ~event.busy
Operation == event.kind = "send" =>
    CASE event.op = "register" -> page = "missing"
      [] event.op = "create" -> page = "list"
      [] OTHER -> page = "detail" /\ target = "app" /\ event.valid
CurrentWrite == event.kind = "write" =>
    (event.stale => page = event.before /\ target = event.prior)
ReadAgain == event.kind = "write" =>
    (~event.stale => IF event.ok THEN page = "reload" /\ (target = "app") = (event.op \in {"patch","create"})
                     ELSE page = "failed" /\ target = event.prior)
====
