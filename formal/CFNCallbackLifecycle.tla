----------------------- MODULE CFNCallbackLifecycle -----------------------
EXTENDS Naturals
VARIABLES row, generation, live, late, count, proof, checkpoint
vars == <<row, generation, live, late, count, proof, checkpoint>>
Terminal == {"SUCCESS", "FAILED", "CANCELLED", "EXPIRED"}
States == Terminal \cup {"EMPTY", "PENDING"}
Receipt(s, r) == [state |-> s, reply |-> r]
Empty == Receipt("EMPTY", "NONE")
Init == /\ row = Empty /\ generation = 0 /\ live = FALSE /\ late = FALSE /\ count = 0
        /\ proof = [scope |-> TRUE, timely |-> TRUE, pending |-> TRUE, retired |-> TRUE]
        /\ checkpoint = Empty

Issue == /\ row.state = "EMPTY" /\ generation < 2
         /\ row' = Receipt("PENDING", "NONE") /\ generation' = generation + 1
         /\ live' = TRUE /\ late' = FALSE /\ count' = 0
         /\ checkpoint' = Empty /\ UNCHANGED proof

Tick == /\ row.state = "PENDING" /\ ~late /\ late' = TRUE
        /\ UNCHANGED <<row, generation, live, count, proof, checkpoint>>

Submit(team, nonce, shape, result) ==
    /\ row.state = "PENDING"
    /\ live /\ team = "owned" /\ nonce = generation /\ shape
    /\ ~late
    /\ row' = Receipt(result, result) /\ count' = count + 1
    /\ proof' = [proof EXCEPT !.scope = (live /\ team = "owned" /\ nonce = generation /\ shape),
                      !.timely = ~late, !.pending = (row.state = "PENDING")]
    /\ checkpoint' = Empty /\ UNCHANGED <<generation, live, late>>

CancelOrExpire == /\ row.state = "PENDING"
                  /\ row' = Receipt(IF late THEN "EXPIRED" ELSE "CANCELLED", "NONE")
                  /\ checkpoint' = Empty
                  /\ UNCHANGED <<generation, live, late, count, proof>>

Restart == /\ live /\ live' = FALSE /\ checkpoint' = row
           /\ row' = row
           /\ UNCHANGED <<generation, late, count, proof>>

Retire == /\ row.state \in Terminal
          /\ row' = Empty /\ live' = FALSE /\ checkpoint' = Empty
          /\ proof' = [proof EXCEPT !.retired = (row.state \in Terminal)]
          /\ UNCHANGED <<generation, late, count>>

Next == Issue \/ Tick \/ CancelOrExpire \/ Restart \/ Retire
        \/ (\E t \in {"owned", "peer"}, n \in 1..2, valid \in BOOLEAN, result \in {"SUCCESS", "FAILED"} :
             Submit(t, n, valid, result))

TypeOK == /\ row.state \in States /\ row.reply \in {"NONE", "SUCCESS", "FAILED"}
          /\ generation \in 0..2 /\ live \in BOOLEAN /\ late \in BOOLEAN /\ count \in Nat
SingleWinner == proof.pending /\ count <= 1
BoundInvocation == proof.scope
BeforeDeadline == proof.timely
ReplyMatchesDisposition == row.reply = IF row.state \in {"SUCCESS", "FAILED"} THEN row.state ELSE "NONE"
RestartPreservesRecord == checkpoint.state = "EMPTY" \/ checkpoint = row
TerminalRetirement == proof.retired
Spec == Init /\ [][Next]_vars
=============================================================================
