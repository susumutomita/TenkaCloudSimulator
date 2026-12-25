------------------------ MODULE NetworkSecurityManager ------------------------
(* AWS Network Security Manager over one API Gateway stage, as implemented by
   nsmEvaluate in internal/aws/catalog/nsm_enforce.go: two policies, numbered by
   their priority, each with a published and a draft default action; the web ACL
   that the service makes, and one that the customer owns. Publishing, deploying
   and undeploying evaluate at once; a change that the customer makes to the
   association is evaluated at the next tick. *)
EXTENDS Naturals
Policies == 1..2
Values == {"Allow", "Block", "unset"}
Resolutions == {"OVERRIDE_ASSOCIATION", "RETROFIT", "NO_REMEDIATION"}
VARIABLES resolution, published, draft, deployed, customer, web, ours, settled, op, moved
vars == <<resolution, published, draft, deployed, customer, web, ours, settled, op, moved>>

Effective(pub, dep) ==
  LET setters == {p \in dep : pub[p] # "unset"}
      first == CHOOSE p \in setters : \A q \in setters : p <= q
  IN IF setters = {} THEN "unset" ELSE pub[first]
Lead(dep) == resolution[CHOOSE p \in dep : \A other \in dep : p <= other]

Evaluate(pub, dep) ==
  LET want == Effective(pub, dep)
      next == IF dep = {} THEN IF web = "ours" THEN "none" ELSE web
              ELSE IF web = "customer" /\ Lead(dep) # "OVERRIDE_ASSOCIATION" THEN "customer"
              ELSE IF want # "unset" THEN "ours"
              ELSE IF web = "customer" THEN "customer" ELSE "none"
      retrofit == web = "customer" /\ dep # {} /\ Lead(dep) = "RETROFIT" /\ want # "unset"
  IN /\ web' = next
     /\ ours' = IF next = "ours" THEN want ELSE "unset"
     /\ customer' = IF retrofit THEN want ELSE customer
     /\ settled' = TRUE

Init == /\ resolution \in [Policies -> Resolutions]
        /\ published = [p \in Policies |-> "unset"] /\ draft = [p \in Policies |-> "unset"]
        /\ deployed = {} /\ customer = "Allow" /\ web = "none" /\ ours = "unset"
        /\ settled = TRUE /\ op = "none" /\ moved = FALSE

Moves == moved' = (<<web', ours', customer'>> # <<web, ours, customer>>)
Draft(p, a) == /\ op' = "draft" /\ draft' = [draft EXCEPT ![p] = a]
               /\ UNCHANGED <<published, deployed, web, ours, customer, settled>>
Publish(p) == /\ op' = "publish" /\ published' = [published EXCEPT ![p] = draft[p]]
              /\ Evaluate(published', deployed) /\ UNCHANGED <<draft, deployed>>
Deploy(p) == /\ op' = "deploy" /\ p \notin deployed /\ deployed' = deployed \cup {p}
             /\ Evaluate(published, deployed') /\ UNCHANGED <<draft, published>>
Undeploy(p) == /\ op' = "undeploy" /\ p \in deployed /\ deployed' = deployed \ {p}
               /\ Evaluate(published, deployed') /\ UNCHANGED <<draft, published>>
Associate(w) == /\ op' = "associate" /\ web' = w /\ settled' = FALSE
                /\ UNCHANGED <<draft, published, deployed, ours, customer>>
Tick == /\ op' = "tick" /\ Evaluate(published, deployed) /\ UNCHANGED <<draft, published, deployed>>

Next == /\ \/ \E p \in Policies : Publish(p) \/ Deploy(p) \/ Undeploy(p) \/ (\E a \in Values : Draft(p, a))
           \/ \E w \in {"none", "customer"} : Associate(w)
           \/ Tick
        /\ Moves /\ UNCHANGED resolution

TypeOK == /\ resolution \in [Policies -> Resolutions] /\ published \in [Policies -> Values] /\ draft \in [Policies -> Values]
          /\ deployed \subseteq Policies /\ customer \in {"Allow", "Block"} /\ web \in {"none", "ours", "customer"}
          /\ ours \in Values /\ settled \in BOOLEAN /\ moved \in BOOLEAN

\* The policy with the lowest number that sets a value decides it.
Wanted == IF 1 \in deployed /\ published[1] # "unset" THEN published[1]
          ELSE IF 2 \in deployed THEN published[2] ELSE "unset"
Decider == IF 1 \in deployed THEN resolution[1] ELSE resolution[2]
HighestPriorityWins == settled /\ web = "ours" => ours = Wanted
UnprotectedIsProtected == settled /\ Wanted # "unset" => web # "none"
OverrideReplaces == settled /\ deployed # {} /\ Wanted # "unset" /\ Decider = "OVERRIDE_ASSOCIATION" => web = "ours"
RetrofitApplies == settled /\ web = "customer" /\ Wanted # "unset" /\ deployed # {} /\ Decider = "RETROFIT" => customer = Wanted
DraftWithoutEffect == op = "draft" => ~moved
NothingLeft == settled /\ deployed = {} => web # "ours" /\ ours = "unset"
CustomerACLKept == (\A p \in Policies : resolution[p] # "RETROFIT") => customer = "Allow"
Spec == Init /\ [][Next]_vars
=============================================================================
