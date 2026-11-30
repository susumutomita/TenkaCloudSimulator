--------------------- MODULE CognitoFederationNativeAdmission ----------------
EXTENDS Naturals

\* Opt-in native dispatch, selected client replacement, and readback. A
\* hosted probe only checks a captured pool revision, not SAML or issuance.
\* Signatures, complete input decoding and SQLite refinement are separate.
CONSTANT StepLimit, None
VARIABLE s
Local == <<"local","east",1>>
PeerAccount == <<"other","east",1>>
PeerRegion == <<"local","west",1>>
Sibling == <<"local","east",2>>
Keys == {Local, PeerAccount, PeerRegion, Sibling}
Primary == 1
OtherClient == 2
MissingClient == 3
ClientIDs == {Primary, OtherClient, MissingClient}
Profiles == {"first", "second"}
UpdateShapes == {"complete", "partial", "unsupported"}
Rows == [live : BOOLEAN, provider : BOOLEAN, alternate : BOOLEAN,
         clients : [ClientIDs -> (Profiles \cup {None})], revision : 0..StepLimit]
Blank(live) == [live |-> live, provider |-> FALSE, alternate |-> FALSE,
                clients |-> [id \in ClientIDs |-> None], revision |-> 0]
Existing(alternate) == [Blank(TRUE) EXCEPT !.provider = TRUE, !.alternate = alternate,
                           !.clients[Primary] = "first", !.clients[OtherClient] = "first"]
Writes == {"CreateProvider", "CreateClient", "UpdateClient"}
Reads == {"DescribeProvider", "DescribeClient"}
ConfigOps == Writes \cup Reads
Ops == ConfigOps \cup {"LegacyPool", "Login", "Other"}
Replies == {"unauthenticated", "unsupported", "input", "denied", "missing", "duplicate", "legacy", "internal", "ok"}
Projections == {None, "provider", "client", "raw"}
ClientViews == {None} \cup [pool : Keys, id : ClientIDs, binding : Profiles]
Pending == {None} \cup [pool : {Local}, id : {Primary}, revision : 0..StepLimit]
Proofs == {"verified", "unsigned", "dummy", "browser", "wrongService"}
Grants == {"exact", "wrongAction", "wrongPool", "denied"}
R == [op : Ops, enabled : BOOLEAN, proof : Proofs, direct : BOOLEAN, sdk : BOOLEAN,
      shape : BOOLEAN, scoped : BOOLEAN, iam : Grants, client : ClientIDs, profile : Profiles,
      updateShape : UpdateShapes, pin : BOOLEAN, commit : BOOLEAN]
Request(op) == [op |-> op, enabled |-> TRUE, proof |-> "verified", direct |-> TRUE,
                sdk |-> TRUE, shape |-> TRUE, scoped |-> TRUE, iam |-> "exact",
                client |-> Primary, profile |-> "first", updateShape |-> "complete", pin |-> TRUE, commit |-> TRUE]
Inputs ==
  LET r == Request("CreateProvider")
      client == Request("DescribeClient")
      desc == Request("DescribeProvider")
      update == [Request("UpdateClient") EXCEPT !.profile = "second"]
  IN {Request(op) : op \in Ops}
     \cup {[Request(op) EXCEPT !.enabled = FALSE] : op \in Ops}
     \cup {[r EXCEPT !.proof = proof] : proof \in Proofs}
     \cup {[update EXCEPT !.proof = proof] : proof \in Proofs}
     \cup {[update EXCEPT !.client = id] : id \in ClientIDs}
     \cup {[client EXCEPT !.client = id] : id \in ClientIDs}
     \cup {[update EXCEPT !.iam = grant] : grant \in Grants}
     \cup {[update EXCEPT !.updateShape = shape] : shape \in UpdateShapes}
     \cup {[update EXCEPT !.direct = FALSE], [update EXCEPT !.sdk = FALSE],
            [update EXCEPT !.scoped = FALSE], [update EXCEPT !.pin = FALSE],
            [update EXCEPT !.commit = FALSE]}
     \cup {[r EXCEPT !.direct = FALSE], [r EXCEPT !.sdk = FALSE], [r EXCEPT !.shape = FALSE],
            [client EXCEPT !.scoped = FALSE], [desc EXCEPT !.iam = "wrongAction"],
            [client EXCEPT !.iam = "wrongPool"], [r EXCEPT !.iam = "denied"]}

Gate(r) ==
  IF r.proof # "verified" THEN "unauthenticated"
  ELSE IF r.op = "LegacyPool" THEN "legacy"
  ELSE IF ~r.enabled \/ r.op \notin ConfigOps THEN "unsupported"
  ELSE IF ~r.direct \/ ~r.sdk THEN "unauthenticated"
  ELSE IF ~r.shape \/ ~r.scoped THEN "input"
  ELSE IF r.op = "UpdateClient" /\ r.updateShape # "complete" THEN "input"
  ELSE IF r.iam # "exact" THEN "denied"
  ELSE "ok"

UpdateProviderReady(r, row) == r.pin /\ (IF r.profile = "first" THEN row.provider ELSE row.alternate)

Resolve(r, row, admitted) ==
  IF admitted # "ok" THEN admitted
  ELSE IF ~row.live THEN "missing"
  ELSE CASE r.op = "CreateProvider" -> IF row.provider THEN "duplicate" ELSE "ok"
          [] r.op = "CreateClient" -> IF row.provider THEN "ok" ELSE "missing"
          [] r.op = "DescribeProvider" -> IF row.provider THEN "ok" ELSE "missing"
          [] r.op = "UpdateClient" ->
               IF row.clients[r.client] = None \/ ~UpdateProviderReady(r,row) THEN "missing"
               ELSE IF ~r.commit THEN "internal" ELSE "ok"
          [] OTHER -> IF row.clients[r.client] # None THEN "ok" ELSE "missing"

Projection(r, result) ==
  IF result # "ok" THEN None
  ELSE IF r.op \in {"CreateProvider","DescribeProvider"} THEN "provider" ELSE "client"

ClientView(r, row, result) ==
  IF result = "ok" /\ r.op \in {"UpdateClient", "DescribeClient"} THEN
    [pool |-> Local, id |-> r.client, binding |-> row.clients[r.client]]
  ELSE None

Frame(r, row, result, fresh) ==
  IF result # "ok" THEN row
  ELSE CASE r.op = "CreateProvider" -> [row EXCEPT !.provider = TRUE, !.revision = fresh]
          [] r.op = "CreateClient" -> [row EXCEPT !.clients[Primary] = "first", !.revision = fresh]
          [] r.op = "UpdateClient" -> [row EXCEPT !.clients[r.client] = r.profile, !.revision = fresh]
          [] OTHER -> row
Install(rows, next) == [rows EXCEPT ![Local] = next]
Init ==
  s \in {[rows |-> [k \in Keys |-> IF k = Local THEN row ELSE Existing(TRUE)],
           count |-> 0, last |-> None, pending |-> None, hosted |-> None] :
         row \in {Blank(TRUE), Existing(FALSE), Existing(TRUE)}}
Call(r) ==
  /\ s.count < StepLimit
  \* Create allocates one designated fresh slot; no quota or ID generator is modeled.
  /\ (r.op = "CreateClient" => s.rows[Local].clients[Primary] = None)
  /\ LET admitted == Gate(r)
         old == s.rows[Local]
         result == Resolve(r,old,admitted)
         next == Frame(r,old,result,s.count+1)
     IN s' = [s EXCEPT !.rows = Install(s.rows,next), !.count = @ + 1, !.hosted = None,
                       !.last = [input |-> r, prior |-> s.rows, priorPending |-> s.pending, result |-> result,
                                 touched |-> admitted = "ok", output |-> Projection(r,result),
                                 view |-> ClientView(r,next,result)]]
NativeDelete ==
  /\ s.count < StepLimit
  /\ s' = [s EXCEPT !.rows = Install(s.rows,Blank(FALSE)), !.count = @ + 1, !.last = None, !.hosted = None]

\* Keep one ghost copy of the old capture to check that a different live
\* revision cannot re-adopt it. This does not claim a physical pending purge.
CapturePending ==
  /\ s.count < StepLimit
  /\ s.rows[Local].live /\ s.rows[Local].clients[Primary] # None
  /\ s' = [s EXCEPT !.count = @ + 1, !.last = None, !.hosted = None,
                    !.pending = [pool |-> Local, id |-> Primary, revision |-> s.rows[Local].revision]]
ProbePending ==
  /\ s.count < StepLimit /\ s.pending # None
  /\ LET row == s.rows[s.pending.pool]
         present == row.live /\ row.clients[s.pending.id] # None
     IN s' = [s EXCEPT !.count = @ + 1, !.last = None,
                       !.hosted = IF present /\ s.pending.revision = row.revision THEN "current" ELSE "stale"]
Next == (\E r \in Inputs : Call(r)) \/ NativeDelete \/ CapturePending \/ ProbePending \/ UNCHANGED s

TypeOK ==
  /\ s.rows \in [Keys -> Rows] /\ s.count \in 0..StepLimit
  /\ s.pending \in Pending /\ s.hosted \in {None, "current", "stale"}
  /\ s.last \in {None} \cup [input : R, prior : [Keys -> Rows], priorPending : Pending,
                             result : Replies, touched : BOOLEAN, output : Projections, view : ClientViews]
GateOracle(r) ==
  r.enabled /\ r.proof = "verified" /\ r.op \in ConfigOps /\ r.direct /\ r.sdk /\ r.shape /\ r.scoped /\ r.iam = "exact"
  /\ (r.op # "UpdateClient" \/ r.updateShape = "complete")

ExactNativeAdmission == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
  IN /\ w.touched = GateOracle(r)
     /\ (r.proof # "verified" => w.result = "unauthenticated")
     /\ (r.proof = "verified" /\ r.op = "LegacyPool" => w.result = "legacy")
     /\ (r.proof = "verified" /\ r.op # "LegacyPool" /\ (~r.enabled \/ r.op \notin ConfigOps) => w.result = "unsupported")
     /\ (~GateOracle(r) => w.output = None /\ w.view = None /\ s.rows = w.prior)

NativeProjection == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
      row == w.prior[Local]
      successful == GateOracle(r) /\ row.live /\
        (CASE r.op = "CreateProvider" -> ~row.provider
            [] r.op = "DescribeClient" -> row.clients[r.client] # None
            [] OTHER -> row.provider)
  IN /\ (r.op # "UpdateClient" => (w.result = "ok") = successful)
     /\ IF w.result = "ok"
        THEN w.output = (IF r.op \in {"CreateProvider","DescribeProvider"} THEN "provider" ELSE "client")
        ELSE w.output = None

CanonicalFrame == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
      prior == w.prior[Local]
  IN /\ \A key \in Keys \ {Local} : s.rows[key] = w.prior[key]
     /\ s.pending = w.priorPending
     /\ IF w.result = "ok" /\ r.op \in Writes
        THEN CASE r.op = "CreateProvider" -> s.rows[Local] = [prior EXCEPT !.provider = TRUE, !.revision = s.count]
               [] r.op = "CreateClient" -> s.rows[Local] = [prior EXCEPT !.clients[Primary] = "first", !.revision = s.count]
               [] OTHER -> s.rows[Local] = [prior EXCEPT !.clients[r.client] = r.profile,
                                                        !.revision = s.rows[Local].revision]
        ELSE s.rows = w.prior

UpdateCommit == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
      prior == w.prior[Local]
      matched == prior.live /\ prior.clients[r.client] # None /\ r.pin /\
                 ((r.profile = "first" /\ prior.provider) \/ (r.profile = "second" /\ prior.alternate))
  IN IF r.op # "UpdateClient" \/ ~GateOracle(r) THEN TRUE
     ELSE IF ~matched THEN w.result = "missing"
     ELSE IF ~r.commit THEN w.result = "internal"
     ELSE /\ w.result = "ok"
          /\ s.rows[Local].revision = s.count
          /\ s.rows[Local].revision > prior.revision

ExactClientView == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
      expected == IF r.op = "UpdateClient" THEN r.profile ELSE w.prior[Local].clients[r.client]
  IN IF w.result = "ok" /\ r.op \in {"UpdateClient", "DescribeClient"}
     THEN /\ w.view = [pool |-> Local, id |-> r.client, binding |-> expected]
          /\ s.rows[Local].clients[r.client] = expected
     ELSE w.view = None

HostedRevisionFence == IF s.hosted = None THEN TRUE ELSE
  LET old == s.pending
      row == s.rows[Local]
  IN /\ old # None
     /\ (s.hosted = "current") =
        (old.pool = Local /\ row.live /\ old.revision = row.revision /\ row.clients[old.id] # None)
=============================================================================
