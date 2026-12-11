------------------------ MODULE VPCLatticeRequestPath ------------------------
EXTENDS Naturals
VARIABLES net, svc, av, as, na, sa, np, sp, count, last, changed, permit
cfg == <<net, svc, av, as, na, sa, np, sp, count>>
vars == <<net, svc, av, as, na, sa, np, sp, count, last, changed, permit>>
Auth == {"allow", "implicit", "explicit"}
Types == {"NONE", "AWS_IAM"}
Policies == {"none", "allow", "silent", "deny"}
Kinds == {"none", "unresolved", "denied", "routed"}
Reasons == {"none", "Identity", "Network", "Service"}
NoRequest == [kind |-> "none", reason |-> "none", id |-> "allow"]

Init == /\ net = TRUE /\ svc = TRUE /\ av = FALSE /\ as = FALSE
        /\ na = "NONE" /\ sa = "NONE" /\ np = "none" /\ sp = "none" /\ count = 0
        /\ last = NoRequest /\ permit = "allow" /\ changed = FALSE

\* One control-plane call: it changes the configuration only when the caller
\* is allowed and the guard of the operation holds. changed records whether
\* the call altered anything, and the record of the last request is cleared.
Write(a, guard, n, s, v, x, tn, ts, pn, ps, c) ==
  /\ permit' = a /\ last' = NoRequest
  /\ IF a = "allow" /\ guard
       THEN /\ net' = n /\ svc' = s /\ av' = v /\ as' = x /\ na' = tn /\ sa' = ts
            /\ np' = pn /\ sp' = ps /\ count' = c
            /\ changed' = (<<n, s, v, x, tn, ts, pn, ps, c>> # cfg)
       ELSE UNCHANGED cfg /\ changed' = FALSE

AssociateService(a) == Write(a, net /\ svc /\ ~as, net, svc, av, TRUE, na, sa, np, sp, count + 1)
AssociateVpc(a) == Write(a, net /\ ~av, net, svc, TRUE, as, na, sa, np, sp, count)
DisassociateService(a) == as /\ Write(a, as, net, svc, av, FALSE, na, sa, np, sp, count - 1)
DisassociateVpc(a) == Write(a, av, net, svc, FALSE, as, na, sa, np, sp, count)
DeleteNetwork(a) == Write(a, net /\ ~av /\ ~as, FALSE, svc, av, as, "NONE", sa, "none", sp, count)
DeleteService(a) == Write(a, svc /\ ~as, net, FALSE, av, as, na, "NONE", np, "none", count)
SetNetworkAuth(a, t) == Write(a, net, net, svc, av, as, t, sa, np, sp, count)
SetServiceAuth(a, t) == Write(a, svc, net, svc, av, as, na, t, np, sp, count)
SetNetworkPolicy(a, p) == Write(a, net, net, svc, av, as, na, sa, p, sp, count)
SetServicePolicy(a, p) == Write(a, svc, net, svc, av, as, na, sa, np, p, count)

Enabled == na = "AWS_IAM" \/ sa = "AWS_IAM"
\* One data-plane request by a caller whose identity policy answers id.
Request(id) ==
  LET kind == IF ~(av /\ as) THEN "unresolved"
              ELSE IF ~Enabled THEN "routed"
              ELSE IF id # "allow" THEN "denied"
              ELSE IF na = "AWS_IAM" /\ np # "allow" THEN "denied"
              ELSE IF sa = "AWS_IAM" /\ sp # "allow" THEN "denied"
              ELSE "routed"
      reason == IF kind # "denied" THEN "none"
                ELSE IF id # "allow" THEN "Identity"
                ELSE IF na = "AWS_IAM" /\ np # "allow" THEN "Network"
                ELSE "Service"
  IN /\ last' = [kind |-> kind, reason |-> reason, id |-> id]
     /\ UNCHANGED <<cfg, changed, permit>>

Next == \/ \E a \in Auth : \/ AssociateService(a) \/ AssociateVpc(a) \/ DisassociateService(a)
                           \/ DisassociateVpc(a) \/ DeleteNetwork(a) \/ DeleteService(a)
                           \/ \E t \in Types : SetNetworkAuth(a, t) \/ SetServiceAuth(a, t)
                           \/ \E p \in Policies : SetNetworkPolicy(a, p) \/ SetServicePolicy(a, p)
        \/ \E id \in Auth : Request(id)

\* A request leaves the configuration as it saw it, and every write clears
\* the record, so the properties of the last request read the current state.
TypeOK == /\ net \in BOOLEAN /\ svc \in BOOLEAN /\ av \in BOOLEAN /\ as \in BOOLEAN
          /\ na \in Types /\ sa \in Types /\ np \in Policies /\ sp \in Policies /\ count \in 0..1
          /\ permit \in Auth /\ changed \in BOOLEAN /\ last.kind \in Kinds /\ last.reason \in Reasons
NoOrphanAssociation == (as => net /\ svc) /\ (av => net)
CountMatches == count = IF as THEN 1 ELSE 0
FailedWriteFrame == permit # "allow" => ~changed
ResolvedRoute == last.kind = "routed" => av /\ as
AuthorizedRoute == last.kind = "routed" /\ (na = "AWS_IAM" \/ sa = "AWS_IAM") =>
  /\ last.id = "allow"
  /\ na = "AWS_IAM" => np = "allow"
  /\ sa = "AWS_IAM" => sp = "allow"
InactivePolicyIgnored == last.kind = "denied" => na = "AWS_IAM" \/ sa = "AWS_IAM"
DenialReason == last.kind = "denied" => last.reason =
  IF last.id # "allow" THEN "Identity"
  ELSE IF na = "AWS_IAM" /\ np # "allow" THEN "Network" ELSE "Service"
=============================================================================
