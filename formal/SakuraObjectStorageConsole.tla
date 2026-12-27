-------------------- MODULE SakuraObjectStorageConsole --------------------
EXTENDS Naturals

\* A new mount changes the identity or request binding. A new revision
\* changes site or refreshes the same site. One retired task can reply late.
VARIABLES mount, rev, site, page, pending, event
vars == <<mount, rev, site, page, pending, event>>
Sites == {"isk01", "tky01"}
Account == {"empty", "buckets", "permissions", "both"}
HasBucket == {"buckets", "both"}
HasGrant == {"permissions", "both"}
Deletes == {"close", "drop", "revoke"}
Operations == Deletes \cup {"register", "create", "grant", "edit", "usage"}
Task(m,v,s,k) == [ctx |-> m, seq |-> v, at |-> s, kind |-> k]
Active == {r \in pending : r.ctx = mount /\ r.seq = rev}
Idle == [kind |-> "idle"]

Init ==
    /\ mount = 0 /\ rev = 0 /\ site = "isk01" /\ page = "hidden"
    /\ pending = {} /\ event = Idle

Mount ==
    /\ mount < 2 /\ pending = Active
    /\ mount' = mount + 1 /\ rev' = 0 /\ site' = "isk01"
    /\ \E enabled, local, owner \in BOOLEAN :
        LET admitted == enabled /\ local /\ owner
        IN /\ page' = IF admitted THEN "loading" ELSE "hidden"
           /\ pending' = IF admitted THEN pending \cup {Task(mount',0,site',"read")} ELSE pending
           /\ event' = [kind |-> "mount", enabled |-> enabled, local |-> local, owner |-> owner]

RefreshOrSwitch ==
    /\ page # "hidden" /\ rev = 0 /\ pending = Active
    /\ \A r \in Active : r.kind # "write"
    /\ site' \in Sites /\ rev' = rev + 1 /\ page' = "loading"
    /\ pending' = pending \cup {Task(mount,rev',site',"read")}
    /\ event' = Idle /\ UNCHANGED mount

\* Only an account GET 404 permits registration. The overview includes
\* quota, bucket names and permission controls referencing those names.
Answers(k) == IF k = "usage" THEN {"usage","invalidUsage"}
              ELSE Account \cup {"missing","denied","unknownBucket"}
Project(a,k) ==
    IF a \in {"denied","unknownBucket","invalidUsage"} THEN
        IF k = "reload" THEN "savedFailed" ELSE "failed"
    ELSE a

ReadReply(r) ==
    /\ r.kind # "write"
    /\ \E a \in Answers(r.kind) :
        LET current == r.ctx = mount /\ r.seq = rev
        IN /\ page' = IF current THEN Project(a,r.kind) ELSE page
           /\ event' = [kind |-> "read", stale |-> r \notin Active, before |-> page,
                        answer |-> a, reload |-> r.kind = "reload"]
    /\ pending' = pending \ {r}
    /\ UNCHANGED <<mount,rev,site>>

\* Valid denotes matching the typed confirmation or checking editable
\* fields. Fresh compares the selected resource with a new overview
\* before replacing a permission or deleting an account, bucket or grant.
\* Federation bucket operations carry the selected site in cluster_id.
Allowed(op) ==
    CASE op = "register" -> page = "missing"
      [] op = "close" -> page \in (Account \ HasBucket)
      [] op \in {"create","grant"} -> page \in Account
      [] op \in {"edit","revoke"} -> page \in HasGrant
      [] op \in {"drop","usage"} -> page \in HasBucket
      [] OTHER -> FALSE
Submit ==
    /\ Active = {}
    /\ \E op \in Operations \cup {"keys","data"}, valid, fresh \in BOOLEAN :
        /\ Allowed(op)
        /\ IF op \in Deletes THEN valid ELSE (op \in {"register","usage"} \/ valid)
        /\ (op \in Deletes \/ op = "edit") => fresh
        /\ LET destination == site
               kind == IF op = "usage" THEN "usage" ELSE "write"
           IN /\ pending' = pending \cup {Task(mount,rev,destination,kind)}
              /\ event' = [kind |-> "send", op |-> op, valid |-> valid,
                           busy |-> Active # {}, fresh |-> fresh]
    /\ UNCHANGED <<mount,rev,site,page>>

\* Only the acknowledgement starts a readback. An interrupted readback
\* retains the acknowledgement and offers a GET without replaying the POST.
WriteReply(r) ==
    /\ r.kind = "write"
    /\ \E ok \in BOOLEAN :
        LET current == r.ctx = mount
            rest == pending \ {r}
        IN /\ page' = IF current THEN (IF ok THEN "saved" ELSE "failed") ELSE page
           /\ pending' = IF current /\ ok THEN rest \cup {Task(mount,rev,site,"reload")} ELSE rest
           /\ event' = [kind |-> "write", stale |-> r \notin Active, before |-> page,
                        prior |-> Active, ok |-> ok]
    /\ UNCHANGED <<mount,rev,site>>

Next == Mount \/ RefreshOrSwitch \/ Submit \/ (\E r \in pending : ReadReply(r) \/ WriteReply(r))
Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ mount \in 0..2 /\ rev \in 0..1 /\ site \in Sites
    /\ page \in Account \cup {"hidden","loading","missing","usage","failed","saved","savedFailed"}
    /\ pending \subseteq [ctx : 1..2, seq : 0..1, at : Sites, kind : {"read","reload","usage","write"}]
Discovery == event.kind = "mount" =>
    (page = "loading") = (event.enabled /\ event.local /\ event.owner)
CurrentRead == event.kind = "read" => (event.stale => page = event.before)
Projection == event.kind = "read" => (~event.stale =>
    IF event.answer \in Account \cup {"missing","usage"} THEN page = event.answer
    ELSE page = IF event.reload THEN "savedFailed" ELSE "failed")
ManagementOnly == event.kind = "send" => event.op \in Operations
SelectedSite == \A r \in Active : r.at = site
SingleAction == event.kind = "send" => ~event.busy
Selection == event.kind = "send" =>
    /\ (page = "missing" /\ event.op = "register") \/ (page \in Account /\ event.op # "register")
    /\ (event.op = "close" => page \notin HasBucket)
    /\ (event.op \in {"drop","usage"} => page \in HasBucket)
    /\ (event.op \in {"edit","revoke"} => page \in HasGrant)
CheckedInput == event.kind = "send" => (event.op \notin {"register","usage"} => event.valid)
SameTarget == event.kind = "send" => (event.op \in {"close","drop","edit","revoke"} => event.fresh)
CurrentWrite == event.kind = "write" => (event.stale => page = event.before /\ Active = event.prior)
Readback == event.kind = "write" => (~event.stale =>
    IF event.ok THEN page = "saved" /\ Active = {Task(mount,rev,site,"reload")}
    ELSE page = "failed" /\ Active = {})
====
