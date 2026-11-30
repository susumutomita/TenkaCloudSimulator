---------------------- MODULE CloudControlParameterRequest ----------------------
EXTENDS Naturals

Teams == {1,2}
Verbs == {"create","update","delete"}
Modes == {"ordinary","noControl","noNative","submissionFailure","revokeControl",
          "revokeNative","stackClaim","wrongExistence","cancel","foreignCancel","badPatch","commitFailure"}
Views == {"self","otherPrincipal","otherRegion","otherTeam","noControlRead","noNativeRead"}
None == [value |-> 0, version |-> 0, description |-> 0]
Old == [value |-> 1, version |-> 1, description |-> 1]
Other == [value |-> 3, version |-> 3, description |-> 3]
VARIABLES owner, verb, mode, phase, rows, events, tokens, reply, same, recovered, draft, view,
          visibleValue, visibleDescription, visibleEvent
vars == <<owner,verb,mode,phase,rows,events,tokens,reply,same,recovered,draft,view,
          visibleValue,visibleDescription,visibleEvent>>
fixed == <<owner,verb,mode>>
observation == <<view,visibleValue,visibleDescription,visibleEvent>>
Peer == 3-owner
InitialOwn == IF (verb="create") = (mode="wrongExistence") THEN Old ELSE None
InitialRows == [t \in Teams |-> IF t=owner THEN InitialOwn ELSE Other]
InitialEvents == [t \in Teams |-> IF t=owner THEN "absent" ELSE "success"]
InitialTokens == [t \in Teams |-> IF t=owner THEN 0 ELSE 2]
AfterResource == CASE verb="create" -> [value |-> 2,version |-> 1,description |-> 2]
                   [] verb="update" -> [InitialOwn EXCEPT !.value=2, !.version=@+1]
                   [] OTHER -> None

(* Each team is a separate DB. A nonzero request token indexes its durable intent;
   the scoped client token / fingerprint is modeled by the same reissue and a
   conflicting one. Admissions and worker checks use separate policy snapshots. *)
Init == /\ owner \in Teams /\ verb \in Verbs /\ mode \in Modes
        /\ (mode="badPatch" => verb="update") /\ draft=0
        /\ phase="new" /\ rows=InitialRows /\ events=InitialEvents /\ tokens=InitialTokens
        /\ reply=0 /\ same=TRUE /\ recovered=FALSE /\ view="self"
        /\ visibleValue=0 /\ visibleDescription=0 /\ visibleEvent="absent"

Submit == /\ phase="new" /\ phase'="submitted"
          /\ LET ok == mode # "noControl" /\ mode # "noNative" /\ mode # "submissionFailure"
             IN /\ events'=IF ok THEN [events EXCEPT ![owner]="pending"] ELSE events
                /\ tokens'=IF ok THEN [tokens EXCEPT ![owner]=1] ELSE tokens
          /\ UNCHANGED <<fixed,rows,reply,same,recovered,draft,observation>>

(* A process restart after a successful submission reopens the same owned row. *)
Reopen == /\ phase="submitted" /\ phase'="reopened"
          /\ UNCHANGED <<fixed,rows,events,tokens,reply,same,recovered,draft,observation>>

(* The update stages its first replacement in a private draft. A failed second patch test
   cannot publish that draft. A single injected terminal-commit failure leaves PENDING and a pristine
   native row; the worker retries that one persisted request after recovery. *)
Attempt == /\ phase="reopened" /\ phase'=IF mode="commitFailure" THEN "backoff" ELSE "attempted"
           /\ rows'=rows /\ events'=events
           /\ draft'=IF verb="update" /\ events[owner]="pending" THEN 2 ELSE 0
           /\ UNCHANGED <<fixed,tokens,reply,same,recovered,observation>>
Recover == /\ phase="backoff" /\ phase'="attempted" /\ recovered'=TRUE
           /\ UNCHANGED <<fixed,rows,events,tokens,reply,same,draft,observation>>
Finish == /\ phase="attempted" /\ phase'="finished"
          /\ LET work == events[owner]="pending"
                 canceled == work /\ mode="cancel"
                 applied == work /\ ~canceled /\ mode # "revokeControl" /\ mode # "revokeNative"
                              /\ mode # "stackClaim" /\ mode # "wrongExistence" /\ mode # "badPatch"
             IN /\ rows'=IF applied THEN [rows EXCEPT ![owner]=AfterResource] ELSE rows
                /\ events'=IF ~work THEN events ELSE
                     [events EXCEPT ![owner]=IF canceled THEN "canceled" ELSE IF applied THEN "success" ELSE "failed"]
          /\ UNCHANGED <<fixed,tokens,reply,same,recovered,draft,observation>>

Retry == /\ phase="finished" /\ phase'="reissued" /\ same' \in BOOLEAN
         /\ reply'=IF tokens[owner]=1 /\ same' THEN 1 ELSE 0
         /\ UNCHANGED <<fixed,rows,events,tokens,recovered,draft,observation>>

(* Parameter reads require both control and native reader grants. Progress is
   scoped to region and principal and requires its own control read grant.
   Descriptions are genuine persisted data but write-only in the type schema.
   The model follows a single target; otherTeam denotes lookup of that target
   from the peer, whose independently populated state remains available to it. *)
Read == /\ phase="reissued" /\ phase'="read" /\ view' \in Views
        /\ visibleValue'=IF view' \in {"self","otherPrincipal"} THEN rows[owner].value ELSE 0
        /\ visibleDescription'=0
        /\ visibleEvent'=IF view' \in {"self","noNativeRead"} THEN events[owner] ELSE "absent"
        /\ UNCHANGED <<fixed,rows,events,tokens,reply,same,recovered,draft>>
Next == Submit \/ Reopen \/ Attempt \/ Recover \/ Finish \/ Retry \/ Read
Spec == Init /\ [][Next]_vars

Admitted == mode \notin {"noControl","noNative","submissionFailure"}
Applicable == Admitted /\ mode \notin {"cancel","revokeControl","revokeNative","stackClaim","wrongExistence","badPatch"}
BeforeWorker == phase \in {"submitted","reopened","backoff","attempted"}
Done == phase \in {"finished","reissued","read"}
ExpectedTerminal == CASE ~Admitted -> "absent" [] mode="cancel" -> "canceled"
                       [] Applicable -> "success" [] OTHER -> "failed"
TypeOK == /\ rows \in [Teams -> [value:0..3,version:0..3,description:0..3]]
          /\ events \in [Teams -> {"absent","pending","success","failed","canceled"}]
          /\ tokens \in [Teams -> 0..2] /\ reply \in 0..2 /\ same \in BOOLEAN
          /\ view \in Views /\ visibleValue \in 0..3 /\ visibleDescription \in 0..3
Admission == BeforeWorker => events[owner]=(IF Admitted THEN "pending" ELSE "absent")
DurableToken == phase#"new" => tokens[owner]=(IF Admitted THEN 1 ELSE 0)
PendingInvisible == BeforeWorker => rows=InitialRows
PeerIsolation == rows[Peer]=Other /\ events[Peer]="success" /\ tokens[Peer]=2
NativeEffect == Done =>
    /\ rows[owner].value=(IF ~Applicable THEN InitialOwn.value ELSE IF verb="delete" THEN 0 ELSE 2)
    /\ rows[owner].version=(IF ~Applicable THEN InitialOwn.version ELSE CASE verb="delete" -> 0 [] verb="create" -> 1 [] OTHER -> 2)
    /\ rows[owner].description=(IF ~Applicable THEN InitialOwn.description ELSE CASE verb="delete" -> 0 [] verb="create" -> 2 [] OTHER -> InitialOwn.description)
RecoveryFrame == recovered=(mode="commitFailure" /\ phase \in {"attempted","finished","reissued","read"})
TerminalResult == Done => events[owner]=ExpectedTerminal
IdempotentReply == phase \in {"reissued","read"} => reply=(IF Admitted /\ same THEN 1 ELSE 0)
ReadBoundary == phase="read" => visibleValue=(IF view \in {"self","otherPrincipal"} THEN rows[owner].value ELSE 0)
ProgressBoundary == phase="read" => visibleEvent=(IF view \in {"self","noNativeRead"} THEN events[owner] ELSE "absent")
WriteOnlyDescription == visibleDescription=0
=============================================================================
