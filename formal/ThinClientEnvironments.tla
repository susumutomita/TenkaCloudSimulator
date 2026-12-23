---------------------- MODULE ThinClientEnvironments ----------------------
\* WorkSpaces Thin Client environments in two Regions: create and delete with
\* recorded client tokens, an authorization decision per request, token
\* expiry, and the activation code issued at creation.
EXTENDS Naturals
CONSTANTS Regions, Ids, Tokens, Params
None == "none"
\* An unrecorded create token; a tuple, so TLC can compare it with recorded ones.
NoCreate == <<>>
VARIABLES env, used, code, ctok, dtok, last, before
vars == <<env, used, code, ctok, dtok, last, before>>

\* What a request saw and answered: the operation, its Region, whether it was
\* a token replay, whether it was refused, and the environment it answered.
Results == {"created", "replayed", "createMismatch", "createDenied", "deleted", "deleteReplayed", "deleteMismatch", "deleteDenied", "notFound", "expired", "start"}

Init == /\ env = [r \in Regions |-> {}]
        /\ used = [r \in Regions |-> {}]
        /\ code = [r \in Regions |-> [e \in Ids |-> 0]]
        /\ ctok = [r \in Regions |-> [t \in Tokens |-> NoCreate]]
        /\ dtok = [r \in Regions |-> [t \in Tokens |-> None]]
        /\ last = [op |-> "start", region |-> None, answer |-> None, token |-> None]
        /\ before = [env |-> env, ctok |-> ctok, dtok |-> dtok, code |-> code]

Snap == before' = [env |-> env, ctok |-> ctok, dtok |-> dtok, code |-> code]

Create(r, t, p, e, allowed) ==
  /\ Snap
  /\ IF ~allowed
     THEN /\ last' = [op |-> "createDenied", region |-> r, answer |-> None, token |-> t]
          /\ UNCHANGED <<env, used, code, ctok, dtok>>
     ELSE IF ctok[r][t] = NoCreate
     THEN /\ e \notin used[r]
          /\ env' = [env EXCEPT ![r] = @ \cup {e}]
          /\ used' = [used EXCEPT ![r] = @ \cup {e}]
          /\ code' = [code EXCEPT ![r][e] = 1]
          /\ ctok' = [ctok EXCEPT ![r][t] = <<e, p>>]
          /\ last' = [op |-> "created", region |-> r, answer |-> e, token |-> t]
          /\ UNCHANGED dtok
     ELSE IF ctok[r][t][2] = p
     THEN /\ last' = [op |-> "replayed", region |-> r, answer |-> ctok[r][t][1], token |-> t]
          /\ UNCHANGED <<env, used, code, ctok, dtok>>
     ELSE /\ last' = [op |-> "createMismatch", region |-> r, answer |-> None, token |-> t]
          /\ UNCHANGED <<env, used, code, ctok, dtok>>

Delete(r, t, e, allowed) ==
  /\ Snap
  /\ IF ~allowed
     THEN /\ last' = [op |-> "deleteDenied", region |-> r, answer |-> None, token |-> t]
          /\ UNCHANGED <<env, used, code, ctok, dtok>>
     ELSE IF dtok[r][t] = e
     THEN /\ last' = [op |-> "deleteReplayed", region |-> r, answer |-> e, token |-> t]
          /\ UNCHANGED <<env, used, code, ctok, dtok>>
     ELSE IF dtok[r][t] # None
     THEN /\ last' = [op |-> "deleteMismatch", region |-> r, answer |-> None, token |-> t]
          /\ UNCHANGED <<env, used, code, ctok, dtok>>
     ELSE IF e \in env[r]
     THEN /\ env' = [env EXCEPT ![r] = @ \ {e}]
          /\ code' = [code EXCEPT ![r][e] = 0]
          /\ dtok' = [dtok EXCEPT ![r][t] = e]
          /\ last' = [op |-> "deleted", region |-> r, answer |-> e, token |-> t]
          /\ UNCHANGED <<used, ctok>>
     ELSE /\ last' = [op |-> "notFound", region |-> r, answer |-> None, token |-> t]
          /\ UNCHANGED <<env, used, code, ctok, dtok>>

\* A recorded token is forgotten after its lifetime.
Expire(r, t) ==
  /\ ctok[r][t] # NoCreate \/ dtok[r][t] # None
  /\ Snap
  /\ ctok' = [ctok EXCEPT ![r][t] = NoCreate]
  /\ dtok' = [dtok EXCEPT ![r][t] = None]
  /\ last' = [op |-> "expired", region |-> r, answer |-> None, token |-> t]
  /\ UNCHANGED <<env, used, code>>

Next == \/ \E r \in Regions, t \in Tokens, p \in Params, e \in Ids, a \in BOOLEAN : Create(r, t, p, e, a)
        \/ \E r \in Regions, t \in Tokens, e \in Ids, a \in BOOLEAN : Delete(r, t, e, a)
        \/ \E r \in Regions, t \in Tokens : Expire(r, t)

TokenValue == {NoCreate} \cup (Ids \X Params)
TypeOK == /\ env \in [Regions -> SUBSET Ids] /\ used \in [Regions -> SUBSET Ids]
          /\ code \in [Regions -> [Ids -> {0, 1}]]
          /\ ctok \in [Regions -> [Tokens -> TokenValue]]
          /\ dtok \in [Regions -> [Tokens -> {None} \cup Ids]]
          /\ last.op \in Results

\* Every live environment carries an activation code, and only live ones do.
CodedEnvironments == \A r \in Regions, e \in Ids : (code[r][e] = 1) <=> (e \in env[r])
\* A replayed create answers the environment the token created.
CreateReplayAnswersFirst == last.op = "replayed" => last.answer = before.ctok[last.region][last.token][1]
\* A refused, replayed or not-found request changes nothing.
RefusalFrame == last.op \in {"replayed", "createMismatch", "createDenied", "deleteReplayed", "deleteMismatch", "deleteDenied", "notFound"} =>
                  /\ env = before.env /\ ctok = before.ctok /\ dtok = before.dtok /\ code = before.code
\* A recorded delete token names an environment that is gone.
RecordedDeleteIsGone == \A r \in Regions, t \in Tokens : dtok[r][t] # None => dtok[r][t] \notin env[r]
\* A request changes only its own Region.
PeerRegionFrame == last.op # "start" =>
                     \A r \in Regions \ {last.region} :
                       /\ env[r] = before.env[r] /\ ctok[r] = before.ctok[r] /\ dtok[r] = before.dtok[r] /\ code[r] = before.code[r]
=============================================================================
