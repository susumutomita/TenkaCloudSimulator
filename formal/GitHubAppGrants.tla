------------------------ MODULE GitHubAppGrants ------------------------
EXTENDS Naturals

\* One configured app, the user of installation 1 and one tracked token.
\* A repository is addressed by its pinned ID. 13 is an unselected sibling.
Installs == {1,2}
Repos == {11,12,13,21}
Pins(i) == CASE i = 1 -> {11,12} [] i = 2 -> {21} [] OTHER -> {}
Actors == {"app","user","token","invalid"}
Git == {"refs","uploadPack"}
Reads == {"list","userList","metadata","branches"} \cup Git

VARIABLES grant, now, revoked, event
vars == <<grant,now,revoked,event>>
Grant(i,scope,read) == [installation |-> i, ids |-> scope, contents |-> read]
None == Grant(0,{},FALSE)
Idle == [kind |-> "idle"]
Init ==
    /\ grant = None /\ now = 0 /\ revoked = FALSE
    /\ event = [kind |-> "start"]

\* Empty selection means omitted. Names and IDs are resolved against the
\* installation pins. "stale" means a pin failed the pre-issue lookup.
\* Other live grants can occupy either or both slots.
Issue ==
    /\ event.kind = "start"
    /\ \E i \in {1,2,3}, requested \in SUBSET Repos, read \in BOOLEAN,
          occupied \in 0..2, fault \in {"none","badJWT","write","stale"} :
        LET scope == IF requested = {} THEN Pins(i) ELSE requested
            allow == /\ i \in Installs /\ scope \subseteq Pins(i)
                     /\ fault # "badJWT" /\ occupied < 2 /\ fault # "write"
                     /\ fault # "stale"
        IN /\ grant' = IF allow THEN Grant(i,scope,read) ELSE None
           /\ event' = [kind |-> "issue", id |-> i, wanted |-> requested,
                        contents |-> read, prior |-> occupied, fault |-> fault]
    /\ UNCHANGED <<now,revoked>>

Select ==
    /\ \E who \in Actors, asUser \in BOOLEAN :
        LET visible == CASE asUser /\ who = "user" -> {1}
                         [] ~asUser /\ who = "app" -> Installs
                         [] OTHER -> {}
        IN event' = [kind |-> "select", actor |-> who, user |-> asUser, ids |-> visible]
    /\ UNCHANGED <<grant,now,revoked>>

\* Tick 1 is the exclusive expiry instant. Both Git requests, every list
\* page and every direct read re-enter here. For lists check one arbitrary
\* candidate at a time. The user listing can target either installation.
Scope(who,op,i) ==
    IF who = "token" /\ grant # None /\ now < 1 /\ ~revoked
       /\ op # "userList" /\ (grant.contents \/ op \in {"list","metadata"})
    THEN grant.ids
    ELSE IF who = "user" /\ (op \in {"metadata","branches"} \/ (op = "userList" /\ i = 1))
         THEN Pins(1) ELSE {}

Read ==
    /\ \E who \in Actors, op \in Reads, repo \in Repos :
        \E i \in (IF op = "userList" THEN Installs ELSE {0}),
          fresh \in {"same","swapped","owner","hidden","external"} :
        LET inScope == repo \in Scope(who,op,i)
            \* A different repository can itself belong to the same grant.
            actual == IF fresh = "swapped" THEN (IF repo = 11 THEN 12 ELSE 11) ELSE repo
            sent == inScope /\ fresh # "external"
            served == sent /\ actual = repo /\ fresh # "owner" /\ fresh # "hidden"
        IN event' = [kind |-> "read", actor |-> who, action |-> op, target |-> i,
                     id |-> repo, status |-> fresh, lookup |-> sent, returned |-> served]
    /\ UNCHANGED <<grant,now,revoked>>

Tick == /\ now < 2 /\ now' = now + 1 /\ UNCHANGED <<grant,revoked,event>>
Revoke ==
    /\ grant # None /\ ~revoked /\ now = 0
    /\ revoked' = TRUE /\ UNCHANGED <<grant,now,event>>
Next ==
    \/ Issue
    \/ /\ event.kind = "idle" /\ (Select \/ Read \/ Tick \/ Revoke)
    \/ /\ event.kind \in {"issue","select","read"}
       /\ event' = Idle /\ UNCHANGED <<grant,now,revoked>>

TypeOK ==
    /\ grant.installation \in 0..3 /\ grant.ids \subseteq Repos
    /\ grant.contents \in BOOLEAN /\ now \in 0..2 /\ revoked \in BOOLEAN
    /\ event.kind \in {"start","issue","idle","read","select"}

Admission ==
    event.kind = "issue" =>
        (grant # None) = (event.fault = "none" /\ event.prior + 1 <= 2
                          /\ event.id \in {1,2}
                          /\ event.wanted \ Pins(event.id) = {})
ExactGrant ==
    /\ grant.ids \subseteq Pins(grant.installation)
    /\ (event.kind = "issue" /\ grant # None =>
           /\ grant.installation = event.id /\ grant.contents = event.contents
           /\ grant.ids = IF event.wanted = {} THEN Pins(event.id) ELSE event.wanted)
Installations ==
    event.kind = "select" =>
        event.ids = IF event.actor = "app" /\ ~event.user THEN {1,2}
                    ELSE IF event.actor = "user" /\ event.user THEN {1} ELSE {}

\* Independent use-time permissions. Do not rely on the issue-time decision
\* alone: a valid list may be followed by revocation before upload-pack.
TokenRead ==
    /\ grant.installation \in Installs /\ now = 0 /\ revoked = FALSE
    /\ event.id \in grant.ids
    /\ (event.action \in {"list","metadata"} \/
        (grant.contents /\ event.action \in ({"branches"} \cup Git)))
UserRead ==
    /\ event.id \in {11,12}
    /\ (event.action \in {"metadata","branches"} \/
        (event.action = "userList" /\ event.target = 1))
Lifetime ==
    event.kind = "read" =>
        (event.lookup /\ event.actor = "token" => now < 1 /\ ~revoked)
Authority ==
    event.kind = "read" =>
        (event.lookup => CASE event.actor = "token" -> TokenRead
                           [] event.actor = "user" -> UserRead
                           [] OTHER -> FALSE)
LocalOnly ==
    event.kind = "read" => (event.lookup => event.status # "external")
PinnedIdentity ==
    event.kind = "read" => (event.returned => event.lookup /\ event.status = "same")
Available ==
    event.kind = "read" =>
        (event.status = "same" /\ ((event.actor = "user" /\ UserRead) \/
                                  (event.actor = "token" /\ TokenRead)) => event.returned)
=========================================================================
