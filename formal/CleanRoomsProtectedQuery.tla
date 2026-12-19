---------------------- MODULE CleanRoomsProtectedQuery ----------------------
\* One collaboration created by the simulator account, the creator's
\* membership, one configured table with an aggregation rule, its association
\* and protected queries over two groups of the table's rows. A query is
\* recorded only for an ACTIVE membership and an authorized caller; it succeeds
\* only with the rule, the association and readable data, and it releases only
\* groups whose distinct count meets the rule's minimum.
EXTENDS Naturals
CONSTANTS Min
VARIABLES collab, member, membership, table, rule, assoc,
          last, released, written, seen, op, prior, granted
vars == <<collab,member,membership,table,rule,assoc,last,released,written,seen,op,prior,granted>>
Groups == {"g1","g2"}
Distinct == [g \in Groups |-> IF g="g1" THEN 1 ELSE 3]
State == <<collab,member,membership,table,rule,assoc>>

Init == /\ collab="exists" /\ member="invited" /\ membership="none"
        /\ table=TRUE /\ rule=FALSE /\ assoc=FALSE
        /\ last="none" /\ released={} /\ written=FALSE /\ seen= <<"none",FALSE,FALSE,FALSE,FALSE>>
        /\ op="none" /\ prior= <<"exists","invited","none",TRUE,FALSE,FALSE>> /\ granted=TRUE

Frame == UNCHANGED <<last,released,written,seen>>

\* A denied or refused write changes nothing.
Refuse(name) == /\ op'=name /\ prior'=State /\ UNCHANGED <<collab,member,membership,table,rule,assoc>> /\ Frame

Join(allowed) ==
  IF allowed /\ collab="exists" /\ member="invited"
  THEN /\ member'="active" /\ membership'="active" /\ op'="join" /\ prior'=State
       /\ UNCHANGED <<collab,table,rule,assoc>> /\ Frame
  ELSE Refuse("denied")

DeleteCollaboration ==
  /\ collab="exists" /\ collab'="deleted" /\ member'="gone"
  /\ membership'=IF membership="active" THEN "collabDeleted" ELSE membership
  /\ op'="deleteCollab" /\ prior'=State /\ UNCHANGED <<table,rule,assoc>> /\ Frame

CreateRule == /\ table /\ ~rule /\ rule'=TRUE /\ op'="rule" /\ prior'=State
              /\ UNCHANGED <<collab,member,membership,table,assoc>> /\ Frame
DeleteRule == /\ rule /\ rule'=FALSE /\ op'="unrule" /\ prior'=State
              /\ UNCHANGED <<collab,member,membership,table,assoc>> /\ Frame

Associate(allowed) ==
  IF allowed /\ membership="active" /\ table /\ ~assoc
  THEN /\ assoc'=TRUE /\ op'="associate" /\ prior'=State
       /\ UNCHANGED <<collab,member,membership,table,rule>> /\ Frame
  ELSE Refuse("denied")

DeleteAssociation == /\ assoc /\ assoc'=FALSE /\ op'="disassociate" /\ prior'=State
                     /\ UNCHANGED <<collab,member,membership,table,rule>> /\ Frame

DeleteTable ==
  IF table /\ ~assoc
  THEN /\ table'=FALSE /\ rule'=FALSE /\ op'="dropTable" /\ prior'=State
       /\ UNCHANGED <<collab,member,membership,assoc>> /\ Frame
  ELSE Refuse("conflict")

DeleteMembership ==
  IF membership="collabDeleted" /\ ~assoc
  THEN /\ membership'="none" /\ op'="leave" /\ prior'=State
       /\ UNCHANGED <<collab,member,table,rule,assoc>> /\ Frame
  ELSE Refuse("conflict")

\* allowed: the caller's IAM decision; permitted: the rule allows the SQL;
\* readable: the association role can read the data and write the result.
Start(allowed, permitted, readable) ==
  IF allowed /\ membership="active"
  THEN LET ok == rule /\ assoc /\ table /\ permitted /\ readable IN
       /\ last'=IF ok THEN "success" ELSE "failed"
       /\ released'=IF ok THEN {g \in Groups : Distinct[g] >= Min} ELSE {}
       /\ written'=(written \/ ok)
       /\ seen'= <<membership,rule,assoc,permitted,readable>>
       /\ op'="query" /\ prior'=State
       /\ UNCHANGED <<collab,member,membership,table,rule,assoc>>
  ELSE Refuse("denied")

Next == \/ \E a \in BOOLEAN : granted'=a /\ (Join(a) \/ Associate(a))
        \/ \E a,p,r \in BOOLEAN : granted'=a /\ Start(a,p,r)
        \/ granted'=TRUE /\ (DeleteCollaboration \/ CreateRule \/ DeleteRule
                             \/ DeleteAssociation \/ DeleteTable \/ DeleteMembership)

TypeOK == /\ collab \in {"exists","deleted"} /\ member \in {"invited","active","gone"}
          /\ membership \in {"none","active","collabDeleted"} /\ table \in BOOLEAN
          /\ rule \in BOOLEAN /\ assoc \in BOOLEAN /\ last \in {"none","success","failed"}
          /\ released \subseteq Groups /\ granted \in BOOLEAN /\ written \in BOOLEAN
AuthorizedWrites == op \in {"join","associate","query"} => granted
QueryNeedsActiveMembership == last # "none" => seen[1]="active"
SuccessNeedsRuleAndAssociation == last="success" => seen[2] /\ seen[3] /\ seen[4] /\ seen[5]
SuppressedGroupsNeverReleased == \A g \in released : Distinct[g] >= Min
FailedQueryReleasesNothing == last="failed" => released={}
RefusalFrame == op \in {"denied","conflict"} => State=prior
NoDanglingAssociation == assoc => table /\ membership # "none"
RuleNeedsTable == rule => table
CreatorLeavesOnlyAfterDeletion == (membership="none" /\ member # "invited") => collab="deleted"
=============================================================================
