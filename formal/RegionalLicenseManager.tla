-------------------- MODULE RegionalLicenseManager --------------------
EXTENDS Naturals
VARIABLES phase, cfg, receipt, old, oldReceipt, command, admitted, intended, shown, peer
vars == <<phase,cfg,receipt,old,oldReceipt,command,admitted,intended,shown,peer>>
Empty == [id |-> 0, current |-> 0, next |-> 0]
Config(id,n,m) == [id |-> id, current |-> n, next |-> m]
NoOp == [status |-> "absent", result |-> Empty, kind |-> "none"]
NewOp(v,k) == [status |-> "pending", result |-> v, kind |-> k]
Ops == {"create","update","delete"}
Init == /\ phase="ready" /\ cfg=Empty /\ receipt=NoOp /\ old=Empty /\ oldReceipt=NoOp
        /\ command="none" /\ admitted=FALSE /\ intended=Empty /\ shown=Empty /\ peer=Empty

Submit(k,id,n,owner,enrolled,registered,committed) ==
 LET eligible == owner /\ enrolled /\ registered /\ n \in 1..2 /\ committed
     slot == IF k="create" THEN cfg=Empty ELSE cfg.id=id
     ok == eligible /\ slot
     value == CASE k="create" -> Config(id,n,n)
                [] k="update" -> Config(id,IF n>cfg.current THEN n ELSE cfg.current,n)
                [] OTHER -> Empty
 IN /\ phase="ready" /\ phase'="submitted" /\ command'=k /\ old'=cfg /\ oldReceipt'=receipt
    /\ admitted'=(owner /\ enrolled /\ registered /\ n \in 1..2 /\ committed /\
                  (IF k="create" THEN cfg=Empty ELSE cfg.id=id))
    /\ intended'=value /\ cfg'=IF ok THEN value ELSE cfg
    /\ receipt'=IF ok THEN NewOp(value,k) ELSE receipt
    /\ UNCHANGED <<shown,peer>>

Finish == /\ phase="submitted" /\ phase'="finished"
          /\ receipt'=IF receipt.status="pending" THEN [receipt EXCEPT !.status="done"] ELSE receipt
          /\ UNCHANGED <<cfg,old,oldReceipt,command,admitted,intended,shown,peer>>
Forget == /\ phase="finished" /\ phase'="forgotten" /\ old'=cfg /\ receipt'=NoOp
          /\ UNCHANGED <<cfg,oldReceipt,command,admitted,intended,shown,peer>>
Observe(local) == /\ phase="finished" /\ phase'="shown" /\ command'=IF local THEN "selfRead" ELSE "otherRead"
                  /\ shown'=IF local THEN cfg ELSE Empty
                  /\ UNCHANGED <<cfg,receipt,old,oldReceipt,admitted,intended,peer>>
AdvanceMonth == /\ phase="finished" /\ phase'="rolled" /\ old'=cfg
                /\ cfg'=[cfg EXCEPT !.current=cfg.next]
                /\ UNCHANGED <<receipt,oldReceipt,command,admitted,intended,shown,peer>>
Reopen == /\ phase \in {"finished","forgotten","shown","rolled"} /\ phase'="ready"
          /\ UNCHANGED <<cfg,receipt,old,oldReceipt,command,admitted,intended,shown,peer>>
Next == (\E k \in Ops, id \in 1..2, n \in 0..3, owner,enrolled,registered,committed \in BOOLEAN :
            Submit(k,id,n,owner,enrolled,registered,committed))
        \/ Finish \/ Forget \/ (\E l \in BOOLEAN : Observe(l)) \/ AdvanceMonth \/ Reopen \/ UNCHANGED vars

TypeOK == /\ phase \in {"ready","submitted","finished","forgotten","shown","rolled"}
          /\ cfg.id \in 0..2 /\ receipt.status \in {"absent","pending","done"}
RejectedAtomic == (phase="submitted" /\ ~admitted) => (cfg=old /\ receipt=oldReceipt)
AcceptedResource == (phase="submitted" /\ admitted) => cfg=intended
AcceptedOperation == (phase="submitted" /\ admitted) => receipt=NewOp(intended,command)
DoneSnapshot == (phase="finished" /\ admitted) =>
                  receipt=[status |-> "done", result |-> intended, kind |-> command]
ForgottenHandle == phase="forgotten" => (receipt=NoOp /\ cfg=old)
PrivateRead == (phase="shown" /\ command="otherRead") => shown=Empty
LocalRead == (phase="shown" /\ command="selfRead") => shown=cfg
CalendarCount == phase="rolled" => (cfg.current=old.next /\ cfg.next=old.next /\ cfg.id=old.id)
PeerFrame == peer=Empty
=============================================================================
