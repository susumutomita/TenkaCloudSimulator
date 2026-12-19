----------------------- MODULE NetworkFirewallFirewalls -----------------------
\* Firewalls, their firewall policy association and protections in one Region,
\* with a peer Region that a request to this Region must never reach.
EXTENDS Naturals, FiniteSets
CONSTANTS Firewalls, Policies, Quota
VARIABLES policies, fw, peer, prior, op, permit, shown
vars == <<policies, fw, peer, prior, op, permit, shown>>

None == "none"
Absent == [live |-> FALSE, policy |-> None, del |-> TRUE, pol |-> TRUE, sub |-> TRUE, subnets |-> 1]
Decisions == {"allow", "deny", "implicit"}
Live == {f \in Firewalls : fw[f].live}
Uses(p) == {f \in Firewalls : fw[f].live /\ fw[f].policy = p}
PeerBaseline == [f \in Firewalls |-> Absent]

Init == /\ policies = {} /\ fw = [f \in Firewalls |-> Absent] /\ peer = PeerBaseline
        /\ prior = fw /\ op = "none" /\ permit = FALSE /\ shown = 0

CreatePolicy(p) == /\ p \notin policies /\ policies' = policies \cup {p}
                   /\ prior' = fw /\ op' = "createPolicy" /\ permit' = TRUE
                   /\ UNCHANGED <<fw, peer, shown>>

\* Deleting a policy that a firewall uses is refused (InvalidOperationException).
DeletePolicy(p) == /\ p \in policies
                   /\ LET ok == Uses(p) = {} IN
                        /\ policies' = IF ok THEN policies \ {p} ELSE policies
                        /\ permit' = ok
                   /\ prior' = fw /\ op' = "deletePolicy" /\ UNCHANGED <<fw, peer, shown>>

\* One firewall request: decisions on the firewall ARN (and the policy ARN for
\* create and associate), an UpdateToken that matches or not, and a target
\* ARN of this Region or of the peer Region.
Request(k, f, p, dFw, dPol, tokenOk, local) ==
  LET authorized == dFw = "allow" /\ (k \notin {"create", "associate"} \/ dPol = "allow")
      cur == fw[f]
      exists == cur.live
      guard == CASE k = "create" -> ~exists /\ p \in policies /\ Cardinality(Live) < Quota
               [] k = "delete" -> exists /\ ~cur.del
               [] k = "associate" -> exists /\ ~cur.pol /\ p \in policies
               [] k = "subnets" -> exists /\ ~cur.sub
               [] OTHER -> exists
      ok == local /\ authorized /\ tokenOk /\ guard
      next == CASE k = "create" -> [live |-> TRUE, policy |-> p, del |-> TRUE, pol |-> TRUE, sub |-> TRUE, subnets |-> 1]
             [] k = "delete" -> Absent
             [] k = "associate" -> [cur EXCEPT !.policy = p]
             [] k = "subnets" -> [cur EXCEPT !.subnets = 2]
             [] OTHER -> [cur EXCEPT !.del = FALSE, !.pol = FALSE, !.sub = FALSE]
  IN /\ prior' = fw /\ op' = k
     /\ permit' = (local /\ dFw = "allow" /\ (k \notin {"create", "associate"} \/ dPol = "allow") /\ tokenOk /\ guard)
     /\ fw' = IF ok THEN [fw EXCEPT ![f] = next] ELSE fw
     \* A request to this Region resolves only this Region's firewalls.
     /\ peer' = IF ~local /\ FALSE THEN [peer EXCEPT ![f] = next] ELSE peer
     /\ UNCHANGED <<policies, shown>>

\* DescribeFirewallPolicy evaluates NumberOfAssociations on read.
ReadPolicy(p) == /\ p \in policies /\ shown' = Cardinality(Uses(p)) /\ op' = p
                 /\ UNCHANGED <<policies, fw, peer, prior, permit>>

Next == \/ \E p \in Policies : CreatePolicy(p) \/ DeletePolicy(p) \/ ReadPolicy(p)
        \/ \E k \in {"create", "delete", "associate", "subnets", "unprotect"}, f \in Firewalls, p \in Policies,
              a, b \in Decisions, t, l \in BOOLEAN : Request(k, f, p, a, b, t, l)

TypeOK == /\ policies \subseteq Policies /\ permit \in BOOLEAN /\ shown \in 0..Cardinality(Firewalls)
          /\ \A f \in Firewalls : fw[f].live \in BOOLEAN
PolicyIntegrity == \A f \in Live : fw[f].policy \in policies
QuotaBound == Cardinality(Live) <= Quota
FailedRequestFrame == (op \in {"create", "delete", "associate", "subnets", "unprotect"} /\ ~permit) => fw = prior
DeleteProtection == (op = "delete" /\ permit) => \A f \in Firewalls : (prior[f].live /\ ~fw[f].live) => ~prior[f].del
PolicyChangeProtection == (op = "associate" /\ permit) => \A f \in Firewalls : prior[f].policy # fw[f].policy => ~prior[f].pol
SubnetChangeProtection == (op = "subnets" /\ permit) => \A f \in Firewalls : prior[f].subnets # fw[f].subnets => ~prior[f].sub
CreateDefaultsProtected == (op = "create" /\ permit) => \A f \in Firewalls : (~prior[f].live /\ fw[f].live) => fw[f].del /\ fw[f].pol /\ fw[f].sub
AssociationCount == op \in Policies => shown = Cardinality(Uses(op))
PeerFrame == peer = PeerBaseline
=============================================================================
