------------------ MODULE CognitoParticipantConsole ------------------
EXTENDS Naturals, Sequences
\* One mounted Console or Scalar participant session. Numeric values denote
\* abstract handles and subjects, not JWT bytes. Requests name the selected
\* physical client/user and origin/region as one scope. A changed selection
\* retires that ticket. Each history has at most two scopes and one family.
VARIABLES scene, pc, st
vars == <<scene, pc, st>>
UI == {"console","scalar"}
Writes == {"signup","login","renew","revoke"}
NeedsGrant == {"renew","revoke","read"}
Step(event) == [op |-> event, field |-> "none", value |-> 0]
See(field,value) == [op |-> "see", field |-> field, value |-> value]
Begin(op) == <<Step(op),Step("dispatch")>>
Read == Begin("read") \o <<Step("answer")>>
PendingSignup == Begin("signup") \o <<Step("enrolled"), See("subject",1), See("verified",0)>>
Grant(ui) == Begin("login") \o <<Step("issued"),See("handle",1),See("verified",0)>> \o
             (IF ui="console" THEN <<Step("answer")>> ELSE Read)
Signed(ui) == PendingSignup \o Grant(ui) \o <<See("verified",1)>>
AfterLoss(outcome) == IF outcome="committed" THEN "lostCommitted" ELSE "lostUncommitted"
History(ui,kind) ==
  CASE kind="grant" -> Signed(ui) \o Begin("renew") \o
         <<Step("issued"),See("handle",2)>> \o
         (IF ui="console" THEN <<Step("answer")>> ELSE Read) \o
         <<See("verified",1),See("writes",3),See("reads",2),See("readWith",2)>>
  [] kind="unavailable" -> <<Step("missing"),See("advertised",FALSE)>> \o Begin("login") \o
         <<See("writes",0),See("handle",0),Step("remount"),See("advertised",TRUE),Step("login"),
           Step("checkError"),Step("dispatch"),See("writes",0),Step("login"),Step("dispatch"),See("writes",1)>>
  [] kind="discoveryChanges" -> <<Step("login"),Step("contextChanged"),Step("dispatch"),
         See("advertised",FALSE),See("writes",0),See("handle",0),Step("remount")>> \o
         Begin("login") \o <<Step("issued")>> \o (IF ui="console" THEN <<Step("answer")>> ELSE Read) \o
         <<See("verified",2),See("writes",1)>>
  [] kind="wrongSubject" -> Signed(ui) \o Begin("read") \o
         <<Step("wrong"),See("verified",0),See("handle",0)>>
  [] kind="wrongIssuerReply" -> Begin("signup") \o
         <<Step("issued"),See("handle",0),See("verified",0)>>
  [] kind="deniedLogin" -> PendingSignup \o Begin("login") \o
         <<Step("denied"),See("handle",0),See("verified",0),See("world",FALSE)>>
  [] kind \in {"committed","uncommitted"} -> Signed(ui) \o Begin("revoke") \o
         <<Step(AfterLoss(kind)),See("unknown",TRUE),See("result","unknown"),
           See("verified",0),See("writes",3),Step("revoke"),Step("dispatch"),See("writes",3)>> \o
         Read \o <<See("world",kind="uncommitted"),See("verified",IF kind="committed" THEN 0 ELSE 1),
                   See("result",IF kind="committed" THEN "unverified" ELSE "observed"),See("writes",3)>>
  [] kind="revoke" -> Signed(ui) \o Begin("revoke") \o
         <<Step("revoked"),See("result","revokeAck"),See("reads",IF ui="console" THEN 2 ELSE 1)>> \o
         (IF ui="console" THEN <<Step("answer"),See("handle",0),See("result","revokeVerified")>>
          ELSE Read \o <<See("result","unverified"),See("handle",1)>>)
  [] kind="lostLogin" -> PendingSignup \o Begin("login") \o
         <<Step("lostCommitted"),See("world",TRUE),See("handle",0),See("verified",0),
           See("unknown",TRUE),Step("login"),Step("dispatch"),See("writes",2),
           Step("discard"),See("handle",0),See("subject",0),See("unknown",FALSE)>>
  [] kind="discardDuringRead" -> Signed(ui) \o Begin("read") \o
         <<Step("discard"),Step("answer"),See("scope",2),See("verified",0),See("handle",0),See("subject",0)>>
  [] kind="retiredIssue" -> Begin("login") \o
         <<Step("discard"),Step("issued"),See("handle",0),See("result","none")>>
  [] kind="retiredDecode" -> <<Step("login"),Step("discard"),Step("dispatch"),See("writes",0),
                                See("scope",2),See("handle",0),See("result","none")>>
  [] kind="replaceDuringIssue" -> Begin("login") \o <<Step("discard")>> \o Begin("login") \o
         <<Step("oldIssued"),See("handle",0),See("ticket",2),Step("issued")>> \o
         (IF ui="console" THEN <<Step("answer")>> ELSE Read) \o
         <<See("verified",2),See("subject",2),See("writes",2),See("reads",1)>>
  [] kind="replaceDuringRead" -> Signed(ui) \o Begin("read") \o <<Step("discard")>> \o Begin("login") \o
         <<Step("issued")>> \o (IF ui="console" THEN <<>> ELSE Begin("read")) \o
         <<Step("oldRead"),See("verified",0),See("ticket",2),Step("answer"),See("verified",2),See("subject",2)>>
  [] kind="ackReadFails" -> PendingSignup \o Begin("login") \o
         <<Step("issued")>> \o (IF ui="console" THEN <<>> ELSE Begin("read")) \o
         <<Step("readError"),See("verified",0),See("handle",1),See("result","unverified")>> \o
         (IF ui="console" THEN <<See("unknown",TRUE),Step("renew"),Step("dispatch"),See("writes",2)>> ELSE <<>>) \o
         Read \o <<See("verified",1),See("result","observed"),See("writes",2)>>
  [] OTHER -> <<Step("signup"),Step("login"),Step("dispatch"),See("writes",1),
                Step("enrolled"),See("subject",1),See("handle",0)>>
Kinds == {"unavailable","discoveryChanges","grant","wrongSubject","wrongIssuerReply","deniedLogin","committed","uncommitted",
          "revoke","lostLogin","discardDuringRead","retiredIssue","retiredDecode","replaceDuringIssue","replaceDuringRead","ackReadFails","busy"}
Start == [advertised |-> TRUE, scope |-> 1, ticket |-> 0, phase |-> "idle", op |-> "none", handle |-> 0,
          subject |-> 0, verified |-> 0, unknown |-> FALSE, result |-> "none",
          writes |-> 0, reads |-> 0, readWith |-> 0, world |-> FALSE]
Init == /\ scene \in [ui:UI, kind:Kinds] /\ pc=0 /\ st=Start
Script == History(scene.ui,scene.kind)
Admit(s,op) == s.phase="idle" /\ s.advertised /\ (op="read" \/ ~s.unknown) /\
               (IF op \in NeedsGrant THEN s.handle#0 ELSE s.handle=0)
StartCall(s,op) == IF Admit(s,op)
                   THEN [s EXCEPT !.phase="preparing", !.op=op, !.ticket=s.scope] ELSE s
Current(s) == s.ticket=s.scope
Dispatch(s) == IF Current(s) /\ s.phase="preparing"
               THEN [s EXCEPT !.phase="sent", !.writes=@+(IF s.op \in Writes THEN 1 ELSE 0),
                              !.reads=@+(IF s.op="read" THEN 1 ELSE 0),
                              !.readWith=IF s.op="read" THEN s.handle ELSE s.readWith] ELSE s
Retire(s) == [Start EXCEPT !.scope=2, !.ticket=s.ticket, !.writes=s.writes,
                         !.reads=s.reads, !.world=s.world]
Issue(s,ui) == [s EXCEPT !.handle=IF s.op="renew" THEN 2 ELSE 1,
      !.phase=IF ui="console" THEN "verifyGrant" ELSE "idle", !.world=TRUE,
      !.readWith=IF ui="console" THEN (IF s.op="renew" THEN 2 ELSE 1) ELSE s.readWith,
      !.result="grantAck", !.reads=@+(IF ui="console" THEN 1 ELSE 0)]
Revoke(s,ui) == [s EXCEPT !.world=FALSE, !.result="revokeAck", !.verified=0,
      !.phase=IF ui="console" THEN "verifyRevoke" ELSE "idle",
      !.reads=@+(IF ui="console" THEN 1 ELSE 0)]
Lose(s,committed) == [s EXCEPT !.phase="idle", !.unknown=TRUE, !.verified=0, !.result="unknown",
      !.world=IF committed THEN s.op# "revoke" ELSE s.world]
ReadPending(s) == s.phase \in {"verifyGrant","verifyRevoke"} \/ (s.phase="sent" /\ s.op="read")
Answer(s,event,ui) ==
  IF event="wrong"
  THEN [s EXCEPT !.handle=0, !.phase="idle", !.verified=0, !.result="unverified"]
  ELSE IF event="readError"
  THEN [s EXCEPT !.phase="idle", !.verified=0, !.result="unverified",
                 !.unknown=IF s.phase \in {"verifyGrant","verifyRevoke"} THEN TRUE ELSE s.unknown]
  ELSE IF ~s.world /\ s.phase="verifyRevoke"
  THEN [s EXCEPT !.handle=0, !.verified=0, !.phase="idle", !.unknown=FALSE, !.result="revokeVerified"]
  ELSE IF ~s.world
  THEN [s EXCEPT !.phase="idle", !.verified=0, !.result="unverified"]
  ELSE [s EXCEPT !.phase="idle", !.verified=s.scope, !.subject=s.scope, !.result="observed",
                 !.unknown=IF ui="console" THEN FALSE ELSE s.unknown]
Apply(s,event,ui) ==
  CASE event \in Writes \cup {"read"} -> StartCall(s,event)
  [] event="dispatch" -> Dispatch(s)
  [] event="discard" -> Retire(s)
  [] event="missing" -> [s EXCEPT !.advertised=FALSE]
  [] event="contextChanged" -> [Retire(s) EXCEPT !.advertised=FALSE]
  [] event="checkError" -> [s EXCEPT !.phase="idle"]
  [] event="remount" -> Retire(s)
  [] event="oldIssued" -> IF s.ticket=1 /\ s.phase="sent" /\ s.op="login" THEN Issue(s,ui) ELSE s
  [] event="oldRead" -> IF s.ticket=1 /\ ReadPending(s) THEN Answer(s,"answer",ui) ELSE s
  [] ~Current(s) -> s
  [] event \in {"answer","wrong","readError"} /\ ReadPending(s) -> Answer(s,event,ui)
  [] s.phase#"sent" -> s
  [] event="enrolled" /\ s.op="signup" -> [s EXCEPT !.phase="idle", !.subject=s.scope, !.result="pending"]
  [] event="issued" /\ s.op \in {"login","renew"} -> Issue(s,ui)
  [] event="revoked" /\ s.op="revoke" -> Revoke(s,ui)
  [] event \in {"lostCommitted","lostUncommitted"} -> Lose(s,event="lostCommitted")
  [] event="denied" -> [s EXCEPT !.phase="idle", !.verified=0, !.result="refused"]
  [] OTHER -> s
Next == /\ pc<Len(Script) /\ pc'=pc+1 /\ UNCHANGED scene
        /\ st'=Apply(st, Script[pc+1].op, scene.ui)
Spec == Init /\ [][Next]_vars
Check(fields) == IF pc=0 THEN TRUE ELSE LET q == Script[pc] IN
                  IF q.op="see" /\ q.field \in fields THEN st[q.field]=q.value ELSE TRUE
IdentityView == Check({"verified","subject"})
HeldGrant == Check({"handle","world","readWith"})
CurrentScope == Check({"scope","ticket","advertised"})
CommandCounts == Check({"writes","reads"})
ReportedOutcome == Check({"result","unknown"})
====
