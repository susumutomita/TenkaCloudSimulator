------------------------- MODULE WorkMailMailboxes -------------------------
\* Users and mailbox metadata of one WorkMail organization. Two users, two
\* addresses on the organization's mail domain and one foreign address. The
\* organization starts Active (created by this release) or Creating (stored by
\* an earlier one) and can be deleted with its users.
VARIABLES org, st, mail, prior, priorMail, lastOp, lastUser, lastAuth, answer, asked, askAuth
vars == <<org,st,mail,prior,priorMail,lastOp,lastUser,lastAuth,answer,asked,askAuth>>
Users == {"u1","u2"}
Domain == {"a1","a2"}
Addresses == Domain \cup {"x"}
Auths == {"allow","deny","implicit"}
Ops == {"create","register","deregister","delete"}

Init == /\ org \in {"Active","Creating"} /\ st=[u \in Users |-> "absent"] /\ mail=[u \in Users |-> "none"]
        /\ prior=st /\ priorMail=mail /\ lastOp="none" /\ lastUser="u1" /\ lastAuth="allow"
        /\ answer="none" /\ asked="u1" /\ askAuth="allow"

Free(addr, u) == \A v \in Users \ {u} : mail[v] # addr

Change(k, u, a, addr) ==
  LET guard == /\ org="Active"
               /\ CASE k="create" -> st[u]="absent"
                    [] k="register" -> st[u]="DISABLED" /\ addr \in Domain /\ Free(addr, u)
                    [] k="deregister" -> st[u]="ENABLED"
                    [] OTHER -> st[u]="DISABLED"
      ok == a="allow" /\ guard
      nextSt == CASE k="create" -> "DISABLED" [] k="register" -> "ENABLED" [] k="deregister" -> "DISABLED" [] OTHER -> "absent"
      nextMail == CASE k="register" -> addr [] OTHER -> "none"
  IN /\ org # "none"
     /\ prior'=st /\ priorMail'=mail /\ lastOp'=k /\ lastUser'=u /\ lastAuth'=a
     /\ st'=IF ok THEN [st EXCEPT ![u]=nextSt] ELSE st
     /\ mail'=IF ok THEN [mail EXCEPT ![u]=nextMail] ELSE mail
     /\ answer'="none" /\ UNCHANGED <<org,asked,askAuth>>

\* DeleteOrganization removes the organization and every user it holds.
DeleteOrganization == /\ org # "none" /\ org'="none"
                      /\ st'=[u \in Users |-> "absent"] /\ mail'=[u \in Users |-> "none"]
                      /\ prior'=st /\ priorMail'=mail /\ lastOp'="deleteOrganization" /\ lastAuth'="allow"
                      /\ answer'="none" /\ UNCHANGED <<lastUser,asked,askAuth>>

\* DescribeUser: authorization on the organization first, then the
\* organization's state, then the user.
Describe(u, a) == /\ asked'=u /\ askAuth'=a
                  /\ answer'=IF a#"allow" THEN "denied" ELSE IF org#"Active" THEN "organization" ELSE IF st[u]="absent" THEN "notfound" ELSE "found"
                  /\ UNCHANGED <<org,st,mail,prior,priorMail,lastOp,lastUser,lastAuth>>

Next == \/ \E k \in Ops, u \in Users, a \in Auths, addr \in Addresses : Change(k, u, a, addr)
        \/ DeleteOrganization
        \/ \E u \in Users, a \in Auths : Describe(u, a)
        \/ UNCHANGED vars

TypeOK == /\ org \in {"Active","Creating","none"} /\ \A u \in Users : st[u] \in {"absent","DISABLED","ENABLED"} /\ mail[u] \in Addresses \cup {"none"}
          /\ answer \in {"none","denied","organization","notfound","found"}
UniqueAddress == \A u, v \in Users : u # v /\ mail[u] # "none" => mail[u] # mail[v]
EnabledHasDomainAddress == \A u \in Users : (st[u]="ENABLED") <=> (mail[u] \in Domain)
DeleteOnlyDisabled == (lastOp="delete" /\ st[lastUser]="absent" /\ prior[lastUser]#"absent") => prior[lastUser]="DISABLED"
RefusedFrame == (lastOp \in Ops /\ lastAuth#"allow") => (st=prior /\ mail=priorMail)
UsersNeedActiveOrganization == \A u \in Users : st[u]#"absent" => org="Active"
DescribeAfterAuthorization == askAuth#"allow" => answer \in {"none","denied"}
DescribeMatchesState == /\ answer="found" => st[asked]#"absent"
                        /\ answer="notfound" => st[asked]="absent"
===========================================================================
