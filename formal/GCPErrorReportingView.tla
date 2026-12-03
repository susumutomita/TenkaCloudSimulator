--------------------- MODULE GCPErrorReportingView ---------------------
EXTENDS Naturals
VARIABLES owner, epoch, request, shown, pending, saved, proof
vars == <<owner, epoch, request, shown, pending, saved, proof>>
Init == /\ owner = FALSE /\ epoch = 0 /\ request = 0 /\ shown = 0
        /\ pending = FALSE /\ saved = FALSE /\ proof = TRUE
Select(actor) == /\ epoch < 2 /\ epoch' = epoch + 1 /\ owner' = actor
                 /\ shown' = 0 /\ request' = 0 /\ pending' = FALSE /\ saved' = FALSE
                 /\ UNCHANGED proof
List == /\ owner /\ epoch > 0 /\ request' = epoch /\ UNCHANGED <<owner, epoch, shown, pending, saved, proof>>
Arrive(g) == /\ request = g /\ g = epoch /\ owner
             /\ shown' = g /\ UNCHANGED <<owner, epoch, request, pending, saved, proof>>
Edit == /\ owner /\ shown = epoch /\ epoch > 0 /\ ~pending /\ pending'=TRUE /\ saved'=FALSE
        /\ UNCHANGED <<owner, epoch, request, shown, proof>>
Reply(g,ok) == /\ pending /\ g = epoch /\ owner /\ pending'=FALSE /\ saved'=ok
               /\ proof'=(~saved' \/ (ok /\ g = epoch /\ owner))
               /\ UNCHANGED <<owner, epoch, request, shown>>
Next == (\E a \in BOOLEAN : Select(a)) \/ List \/ Edit
        \/ (\E g \in 1..2 : Arrive(g)) \/ (\E g \in 1..2, ok \in BOOLEAN : Reply(g,ok))
TypeOK == /\ epoch \in 0..2 /\ request \in 0..2 /\ shown \in 0..2
OwnerView == shown # 0 => owner /\ shown = epoch
NoForeignEdit == pending => owner /\ shown = epoch
AcknowledgedOnly == proof /\ (saved => owner /\ shown = epoch)
Spec == Init /\ [][Next]_vars
====================================================================
