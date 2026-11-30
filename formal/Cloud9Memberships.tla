--------------------------- MODULE Cloud9Memberships ---------------------------
EXTENDS Naturals

\* A single regional environment, one fixed owner and one collaborator ARN.
\* The same collaborator ARN can identify two successive native role generations.
VARIABLES state, last
vars == <<state,last>>
Empty == [environment |-> "absent", owner |-> 0, member |-> 0, perm |-> "none", role |-> 1, issued |-> 0]
Ops == {"verified", "legacy", "issue", "replace", "restart", "invite", "update", "remove", "destroy", "readOwner"}
Modes(op) == CASE op="invite" -> {"ok","foreign","denied","abort"}
               [] op \in {"update","remove"} -> {"ok","owner","denied","abort"}
               [] op="destroy" -> {"ok","denied","abort"}
               [] OTHER -> {"ok"}
Receipt(op,mode,s) == [op |-> op, mode |-> mode, before |-> s]
Init == /\ state = Empty /\ last = Receipt("init","ok",Empty)

EnabledForChange(s,op,mode) ==
    /\ s.environment # "absent"
    /\ mode \notin {"denied","abort"}
    /\ CASE op="invite" -> /\ s.member = 0 /\ mode # "foreign" /\ s.issued = s.role
         [] op \in {"update","remove"} -> s.member # 0 /\ mode # "owner"
         [] OTHER -> TRUE

After(s,op,mode) ==
    CASE op \in {"verified","legacy"} ->
            IF s.environment = "absent"
            THEN [s EXCEPT !.environment=op, !.owner=IF op="verified" THEN 7 ELSE 0] ELSE s
      [] op="issue" -> [s EXCEPT !.issued=s.role]
      [] op="replace" -> [s EXCEPT !.role=2]
      [] op="restart" -> [s EXCEPT !.issued=0]
      [] op="readOwner" -> s
      [] ~EnabledForChange(s,op,mode) -> s
      [] op="invite" -> [s EXCEPT !.member=s.issued, !.perm="reader"]
      [] op="update" -> [s EXCEPT !.perm="writer"]
      [] op="remove" -> [s EXCEPT !.member=0, !.perm="none"]
      [] OTHER -> [s EXCEPT !.environment="absent", !.owner=0, !.member=0, !.perm="none"]

\* A missing verified owner ID prevents an affirmative owner response.
OwnerRead(s) == IF s.environment="verified" THEN s.owner ELSE 0
Next == \E op \in Ops: \E mode \in Modes(op):
            /\ state' = After(state,op,mode)
            /\ last' = Receipt(op,mode,state)
Spec == Init /\ [][Next]_vars

TypeOK == /\ state.environment \in {"absent","legacy","verified"}
          /\ state.owner \in {0,7} /\ state.member \in 0..2
          /\ state.role \in 1..2 /\ state.issued \in 0..2
          /\ state.perm \in {"none","reader","writer"}
          /\ (state.member=0) = (state.perm="none")
Admission == last.op="invite" /\ last.mode \in {"ok","foreign"} /\ state.member # last.before.member =>
    /\ last.mode="ok" /\ last.before.environment # "absent" /\ last.before.member=0
    /\ last.before.issued=last.before.role /\ state.member=last.before.issued /\ state.perm="reader"
LiveOperations == last.before.environment # "absent" /\ last.mode="ok" =>
    /\ (last.op="invite" /\ last.before.member=0 /\ last.before.issued=last.before.role =>
         state.member=last.before.role /\ state.perm="reader")
    /\ (last.op="update" /\ last.before.member#0 => state.perm="writer")
    /\ (last.op="remove" => state.member=0)
    /\ (last.op="destroy" => state.environment="absent")
RefusalFrame == last.mode \in {"denied","abort","owner"} => state=last.before
OwnerIdentity == /\ (state.environment="verified") = (state.owner=7)
                 /\ (last.op="readOwner" => OwnerRead(state)=IF state.environment="verified" THEN 7 ELSE 0)
DurableIdentity == last.op \in {"restart","replace","issue","update"} =>
    /\ state.member=last.before.member
    /\ (last.op="restart" => state.issued=0)
Cleanup == state.environment="absent" => state.member=0 /\ state.owner=0
=============================================================================
