----------------------- MODULE CrossSiteNetworkMutation -----------------------
EXTENDS Naturals

Teams == {1, 2}
Verbs == {"insert", "patch", "delete"}
Modes == {"write", "validate", "interrupt", "cancel"}
VARIABLES target, actor, project, verb, mode, initial, rows, ops, receipts,
          phase, admitted, reply, sameIntent
vars == <<target, actor, project, verb, mode, initial, rows, ops, receipts,
          phase, admitted, reply, sameIntent>>
Peer == 3 - target

(* 0 is absence, 1 is the initial description, 2 is the patched description.
   Only this request can create operation 1. The other team starts with its
   own unrelated operation/receipt 2 to make cross-team overwrites observable. *)
InitialLog == [t \in Teams |-> IF t = target THEN 0 ELSE 2]
NewValue == CASE verb = "insert" -> 1 [] verb = "patch" -> 2 [] OTHER -> 0
CanApply == IF verb = "insert" THEN initial[target] = 0 ELSE initial[target] # 0
Authorized == actor = target /\ project = target
Applicable == CanApply /\ (mode # "validate" \/ verb # "delete")

Init ==
    /\ target \in Teams /\ actor \in Teams /\ project \in Teams
    /\ verb \in Verbs /\ mode \in Modes
    /\ initial \in [Teams -> {0, 1}]
    /\ rows = initial /\ ops = InitialLog /\ receipts = InitialLog
    /\ phase = "ready" /\ admitted = FALSE /\ reply = 0 /\ sameIntent = TRUE

Stage ==
    /\ phase = "ready"
    /\ admitted' = (Authorized /\ Applicable)
    /\ phase' = "staged"
    /\ UNCHANGED <<target, actor, project, verb, mode, initial, rows, ops,
                   receipts, reply, sameIntent>>

Finish ==
    /\ phase = "staged"
    /\ LET publish == admitted /\ mode = "write"
       IN /\ rows' = IF publish THEN [rows EXCEPT ![target] = NewValue] ELSE rows
          /\ ops' = IF publish THEN [ops EXCEPT ![target] = 1] ELSE ops
          /\ receipts' = IF publish THEN [receipts EXCEPT ![target] = 1] ELSE receipts
          /\ reply' = IF publish THEN 1 ELSE 0
    /\ phase' = "finished"
    /\ UNCHANGED <<target, actor, project, verb, mode, initial, admitted, sameIntent>>

Retry(matches) ==
    /\ phase = "finished" /\ receipts[target] = 1
    /\ sameIntent' = matches
    /\ reply' = IF matches THEN receipts[target] ELSE 0
    /\ phase' = "retried"
    /\ UNCHANGED <<target, actor, project, verb, mode, initial, rows,
                   ops, receipts, admitted>>

Next == Stage \/ Finish \/ \E matches \in BOOLEAN : Retry(matches)
Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ rows \in [Teams -> 0..2] /\ ops \in [Teams -> 0..2]
    /\ receipts \in [Teams -> 0..2] /\ reply \in 0..2
    /\ phase \in {"ready", "staged", "finished", "retried"}
    /\ admitted \in BOOLEAN /\ sameIntent \in BOOLEAN
StageAdmission == phase = "staged" => admitted = (actor = target /\ project = target /\ Applicable)
StagedInvisible == phase \in {"ready", "staged"} => rows = initial /\ ops = InitialLog /\ receipts = InitialLog
PeerIsolated == rows[Peer] = initial[Peer] /\ ops[Peer] = InitialLog[Peer] /\ receipts[Peer] = InitialLog[Peer]
DiscardUnchanged ==
    (phase = "finished" /\ (~admitted \/ mode # "write")) =>
        rows = initial /\ ops = InitialLog /\ receipts = InitialLog /\ reply = 0
CommittedTogether ==
    (phase \in {"finished","retried"} /\ admitted /\ mode = "write") =>
        rows[target] = NewValue /\ ops[target] = 1 /\ receipts[target] = ops[target]
ReplyMatchesReceipt ==
    phase = "retried" => reply = (IF sameIntent THEN 1 ELSE 0)
=============================================================================
