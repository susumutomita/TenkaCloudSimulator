------------------------ MODULE DataZoneSubscriptions ------------------------
(* Amazon DataZone publishing and subscription approval in one domain, as
   internal/aws/catalog/datazone*.go stores it. One asset owned by the
   publishing project "pub", two subscribing projects (c1 owned by bob, c2 by
   alice, who also owns pub), two subscription request slots and listing
   revisions up to two. Every write records the IAM decision it was given and
   who decided or revoked, so the invariants observe the guards. *)
EXTENDS Naturals
Principals == {"alice", "bob"}
Projects == {"pub", "c1", "c2"}
Publisher == "pub"
Owner == [p \in Projects |-> IF p = "c1" THEN "bob" ELSE "alice"]
Reqs == {"r1", "r2"}
MaxRev == 2
Decisions == {"allow", "deny", "implicit"}
Statuses == {"none", "pending", "accepted", "rejected"}
Empty == [st |-> "none", proj |-> "c1", rev |-> 0, by |-> "bob"]
Nobody == "nobody"
VARIABLES asset, listing, rev, req, sub, decidedBy, decidedRev, revokedBy, liveDeleted, phase, decision, prior
vars == <<asset, listing, rev, req, sub, decidedBy, decidedRev, revokedBy, liveDeleted, phase, decision, prior>>
state == <<asset, listing, rev, req, sub, decidedBy, decidedRev, revokedBy, liveDeleted>>

Init == /\ asset = TRUE /\ listing = "none" /\ rev = 0
        /\ req = [r \in Reqs |-> Empty] /\ sub = [r \in Reqs |-> "none"]
        /\ decidedBy = [r \in Reqs |-> Nobody] /\ decidedRev = [r \in Reqs |-> 0]
        /\ revokedBy = [r \in Reqs |-> Nobody] /\ liveDeleted = FALSE
        /\ phase = "idle" /\ decision = "allow"
        /\ prior = <<TRUE, "none", 0, [r \in Reqs |-> Empty], [r \in Reqs |-> "none"],
                     [r \in Reqs |-> Nobody], [r \in Reqs |-> 0], [r \in Reqs |-> Nobody], FALSE>>

\* One write: record the decision, then apply the change when every guard holds.
Write(d, ok, change) ==
  /\ phase' = "finished" /\ decision' = d /\ prior' = state
  /\ IF d = "allow" /\ ok THEN change
     ELSE UNCHANGED <<asset, listing, rev, req, sub, decidedBy, decidedRev, revokedBy, liveDeleted>>

Live == \E r \in Reqs : sub[r] = "approved" \/ req[r].st = "pending"

CreateAsset(p, d) == Write(d, ~asset /\ Owner[Publisher] = p,
  asset' = TRUE /\ UNCHANGED <<listing, rev, req, sub, decidedBy, decidedRev, revokedBy, liveDeleted>>)
Publish(p, d) == Write(d, asset /\ Owner[Publisher] = p /\ rev < MaxRev,
  listing' = "active" /\ rev' = rev + 1 /\ UNCHANGED <<asset, req, sub, decidedBy, decidedRev, revokedBy, liveDeleted>>)
Unpublish(p, d) == Write(d, asset /\ Owner[Publisher] = p /\ listing = "active",
  listing' = "inactive" /\ UNCHANGED <<asset, rev, req, sub, decidedBy, decidedRev, revokedBy, liveDeleted>>)
Request(r, p, s, d) ==
  Write(d, /\ asset /\ listing = "active" /\ req[r].st = "none"
           /\ Owner[s] = p
           /\ s # Publisher
           /\ ~\E o \in Reqs : req[o].st = "pending" /\ req[o].proj = s
           /\ ~\E o \in Reqs : sub[o] = "approved" /\ req[o].proj = s,
    IF Owner[Publisher] = p
    THEN /\ req' = [req EXCEPT ![r] = [st |-> "accepted", proj |-> s, rev |-> rev, by |-> p]]
         /\ sub' = [sub EXCEPT ![r] = "approved"]
         /\ decidedBy' = [decidedBy EXCEPT ![r] = p] /\ decidedRev' = [decidedRev EXCEPT ![r] = rev]
         /\ UNCHANGED <<asset, listing, rev, revokedBy, liveDeleted>>
    ELSE /\ req' = [req EXCEPT ![r] = [st |-> "pending", proj |-> s, rev |-> rev, by |-> p]]
         /\ UNCHANGED <<asset, listing, rev, sub, decidedBy, decidedRev, revokedBy, liveDeleted>>)
Accept(r, p, d) ==
  Write(d, /\ Owner[Publisher] = p /\ req[r].st = "pending"
           /\ listing = "active" /\ rev = req[r].rev,
    /\ req' = [req EXCEPT ![r].st = "accepted"]
    /\ sub' = [sub EXCEPT ![r] = "approved"]
    /\ decidedBy' = [decidedBy EXCEPT ![r] = p] /\ decidedRev' = [decidedRev EXCEPT ![r] = rev]
    /\ UNCHANGED <<asset, listing, rev, revokedBy, liveDeleted>>)
Reject(r, p, d) == Write(d, Owner[Publisher] = p /\ req[r].st = "pending",
  /\ req' = [req EXCEPT ![r].st = "rejected"] /\ decidedBy' = [decidedBy EXCEPT ![r] = p]
  /\ UNCHANGED <<asset, listing, rev, sub, decidedRev, revokedBy, liveDeleted>>)
Withdraw(r, p, d) == Write(d, req[r].st \in {"pending", "rejected"} /\ Owner[req[r].proj] = p,
  /\ req' = [req EXCEPT ![r] = Empty] /\ decidedBy' = [decidedBy EXCEPT ![r] = Nobody]
  /\ UNCHANGED <<asset, listing, rev, sub, decidedRev, revokedBy, liveDeleted>>)
Revoke(r, p, d) == Write(d, Owner[Publisher] = p /\ sub[r] = "approved",
  /\ sub' = [sub EXCEPT ![r] = "revoked"] /\ revokedBy' = [revokedBy EXCEPT ![r] = p]
  /\ UNCHANGED <<asset, listing, rev, req, decidedBy, decidedRev, liveDeleted>>)
DeleteAsset(p, d) == Write(d, asset /\ Owner[Publisher] = p /\ ~Live,
  /\ asset' = FALSE /\ listing' = "none" /\ rev' = 0
  /\ req' = [r \in Reqs |-> Empty] /\ sub' = [r \in Reqs |-> "none"]
  /\ decidedBy' = [r \in Reqs |-> Nobody] /\ decidedRev' = [r \in Reqs |-> 0] /\ revokedBy' = [r \in Reqs |-> Nobody]
  /\ liveDeleted' = (liveDeleted \/ Live))

Next == \/ \E p \in Principals, d \in Decisions : CreateAsset(p, d) \/ Publish(p, d) \/ Unpublish(p, d) \/ DeleteAsset(p, d)
        \/ \E r \in Reqs, p \in Principals, s \in Projects, d \in Decisions : Request(r, p, s, d)
        \/ \E r \in Reqs, p \in Principals, d \in Decisions :
             Accept(r, p, d) \/ Reject(r, p, d) \/ Withdraw(r, p, d) \/ Revoke(r, p, d)

TypeOK == /\ asset \in BOOLEAN /\ listing \in {"none", "active", "inactive"} /\ rev \in 0..MaxRev
          /\ req \in [Reqs -> [st : Statuses, proj : Projects, rev : 0..MaxRev, by : Principals]]
          /\ sub \in [Reqs -> {"none", "approved", "revoked"}]
          /\ decidedBy \in [Reqs -> Principals \cup {Nobody}] /\ decidedRev \in [Reqs -> 0..MaxRev]
          /\ revokedBy \in [Reqs -> Principals \cup {Nobody}] /\ liveDeleted \in BOOLEAN
          /\ phase \in {"idle", "finished"} /\ decision \in Decisions
\* An accepted request and its subscription are written together.
AcceptedHasSubscription == \A r \in Reqs : (req[r].st = "accepted") = (sub[r] # "none")
\* Only a member of the publishing project decides and revokes.
DecidedByPublisher == \A r \in Reqs : req[r].st \in {"accepted", "rejected"} => decidedBy[r] = Owner[Publisher]
RevokedByPublisher == \A r \in Reqs : sub[r] = "revoked" => revokedBy[r] = Owner[Publisher]
\* A request is accepted only for the listing revision it was made for.
FreshAcceptance == \A r \in Reqs : req[r].st = "accepted" => decidedRev[r] = req[r].rev
NoSelfSubscription == \A r \in Reqs : req[r].st # "none" => req[r].proj # Publisher
RequesterOwnsSubscriber == \A r \in Reqs : req[r].st # "none" => req[r].by = Owner[req[r].proj]
OnePendingPerProject == \A r, o \in Reqs : (r # o /\ req[r].st = "pending" /\ req[o].st = "pending") => req[r].proj # req[o].proj
OneApprovedPerProject == \A r, o \in Reqs : (r # o /\ sub[r] = "approved" /\ sub[o] = "approved") => req[r].proj # req[o].proj
\* An asset is deleted only after its subscriptions are revoked and its pending requests decided.
RevokeBeforeDelete == ~liveDeleted
NoOrphans == ~asset => (listing = "none" /\ \A r \in Reqs : req[r].st = "none" /\ sub[r] = "none")
AuthorizedChange == (phase = "finished" /\ state # prior) => decision = "allow"
=============================================================================
