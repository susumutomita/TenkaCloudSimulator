--------------------- MODULE CognitoFederationNativeAdmission ----------------
EXTENDS Naturals

\* Opt-in native dispatch, dormant creation, first association, replacement,
\* provider resave and readback. Hosted capture/probe are eligibility only,
\* not SAML or issuance. Signatures, wire decoding and SQLite are separate.
CONSTANT StepLimit, None, RawProvider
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
Dormant == "dormant"
Bindings == Profiles \cup {Dormant}
ProviderLists == {"named", "empty", "omitted", "null"}
Names == {"arbor", "birch"}
CallbackOrders == {<<"a","b">>, <<"b","a">>}
ScopeOrders == {<<"openid","email">>, <<"email","openid">>}
Settings == [name : Names, callbacks : CallbackOrders, scopes : ScopeOrders]
Saved == [name |-> "arbor", callbacks |-> <<"a","b">>, scopes |-> <<"openid","email">>]
UpdateShapes == {"complete", "partial", "unsupported"}
ResaveShapes == {"complete", "missingMetadata", "missingMapping", "metadataURL", "providerType"}
IDPInitModes == {"omitted", "false", "true"}
EffectiveProvider == [issuer : {"issuerA","issuerB"}, redirect : {"targetA","targetB"},
                      certificate : {"pinA","pinB"}, expiry : {"untilA","untilB"}, mapping : {"email","none"}]
FirstProvider == [issuer |-> "issuerA", redirect |-> "targetA", certificate |-> "pinA",
                  expiry |-> "untilA", mapping |-> "email"]
SecondProvider == [issuer |-> "issuerB", redirect |-> "targetB", certificate |-> "pinB",
                   expiry |-> "untilB", mapping |-> "none"]
Rows == [live : BOOLEAN, provider : BOOLEAN, alternate : BOOLEAN,
         registered : [Profiles -> BOOLEAN], clients : [ClientIDs -> (Bindings \cup {None})],
         settings : [ClientIDs -> ({None} \cup Settings)], effective : [Profiles -> ({None} \cup EffectiveProvider)],
         revision : 0..StepLimit]
Blank(live) == [live |-> live, provider |-> FALSE, alternate |-> FALSE,
                registered |-> [p \in Profiles |-> FALSE], clients |-> [id \in ClientIDs |-> None],
                settings |-> [id \in ClientIDs |-> None], effective |-> [p \in Profiles |-> None],
                revision |-> 0]
Existing(alternate) == [Blank(TRUE) EXCEPT !.provider = TRUE, !.alternate = alternate,
                           !.registered["first"] = TRUE, !.registered["second"] = alternate,
                           !.effective["first"] = FirstProvider,
                           !.effective["second"] = IF alternate THEN SecondProvider ELSE None,
                           !.clients[Primary] = "first", !.clients[OtherClient] = "first",
                           !.settings[Primary] = Saved, !.settings[OtherClient] = Saved]
\* A metadata-only provider is present/current but does not carry the
\* registered ID this first association requires. Keep it in the stored row.
DormantReady(registered) == [Existing(TRUE) EXCEPT !.clients[Primary] = Dormant,
                                !.registered["second"] = registered]
Writes == {"CreateProvider", "CreateClient", "UpdateClient"}
Reads == {"DescribeProvider", "DescribeClient", "ResaveProvider"}
ConfigOps == Writes \cup Reads
Ops == ConfigOps \cup {"LegacyPool", "Login", "Other"}
Replies == {"unauthenticated", "unsupported", "input", "denied", "missing", "duplicate", "legacy", "internal", "ok"}
Projections == {None, "provider", "client", "raw"}
ViewProviders == {None, <<>>, <<"first">>, <<"second">>}
ClientViews == {None} \cup [selection : [pool : Keys, id : ClientIDs, binding : Bindings],
                             settings : Settings, providers : ViewProviders]
ProviderViews == {None, RawProvider} \cup [pool : Keys, name : Profiles, kind : {"SAML"},
                                           redirect : {"targetA","targetB"}, mapping : {"email","none"}, idpInit : BOOLEAN]
Pending == {None} \cup [pool : {Local}, id : {Primary}, revision : 0..StepLimit]
Proofs == {"verified", "unsigned", "dummy", "browser", "wrongService"}
Grants == {"exact", "wrongAction", "wrongPool", "denied"}
R == [op : Ops, enabled : BOOLEAN, proof : Proofs, direct : BOOLEAN, sdk : BOOLEAN,
      shape : BOOLEAN, scoped : BOOLEAN, iam : Grants, client : ClientIDs, profile : Profiles,
      providerList : ProviderLists, settings : Settings, updateShape : UpdateShapes, pin : BOOLEAN, commit : BOOLEAN,
      proposed : EffectiveProvider, resaveShape : ResaveShapes, idpInit : IDPInitModes, describeGrant : BOOLEAN]
Request(op) == [op |-> op, enabled |-> TRUE, proof |-> "verified", direct |-> TRUE,
                sdk |-> TRUE, shape |-> TRUE, scoped |-> TRUE, iam |-> "exact",
                client |-> Primary, profile |-> "first", providerList |-> "named",
                settings |-> Saved, updateShape |-> "complete", pin |-> TRUE, commit |-> TRUE,
                proposed |-> FirstProvider, resaveShape |-> "complete", idpInit |-> "omitted", describeGrant |-> FALSE]
Inputs ==
  LET r == Request("CreateProvider")
      client == Request("DescribeClient")
      desc == Request("DescribeProvider")
      update == [Request("UpdateClient") EXCEPT !.profile = "second"]
      create == [Request("CreateClient") EXCEPT !.providerList = "empty"]
      resave == Request("ResaveProvider")
  IN {Request(op) : op \in Ops}
     \cup {[Request(op) EXCEPT !.enabled = FALSE] : op \in Ops}
     \cup {[r EXCEPT !.proof = proof] : proof \in Proofs}
     \cup {[update EXCEPT !.proof = proof] : proof \in Proofs}
     \cup {[update EXCEPT !.client = id] : id \in ClientIDs}
     \cup {[client EXCEPT !.client = id] : id \in ClientIDs}
     \cup {[update EXCEPT !.iam = grant] : grant \in Grants}
     \cup {[update EXCEPT !.updateShape = shape] : shape \in UpdateShapes}
     \cup {[update EXCEPT !.providerList = list] : list \in ProviderLists}
     \cup {[create EXCEPT !.providerList = list] : list \in ProviderLists}
     \cup {[create EXCEPT !.enabled = FALSE], [create EXCEPT !.proof = "unsigned"],
            [create EXCEPT !.shape = FALSE], [create EXCEPT !.scoped = FALSE],
            [create EXCEPT !.iam = "wrongAction"], [create EXCEPT !.commit = FALSE]}
     \cup {[update EXCEPT !.settings.name = "birch"],
            [update EXCEPT !.settings.callbacks = <<"b","a">>],
            [update EXCEPT !.settings.scopes = <<"email","openid">>]}
     \cup {[update EXCEPT !.direct = FALSE], [update EXCEPT !.sdk = FALSE],
            [update EXCEPT !.scoped = FALSE], [update EXCEPT !.pin = FALSE],
            [update EXCEPT !.commit = FALSE]}
     \cup {[resave EXCEPT !.resaveShape = shape] : shape \in ResaveShapes}
     \cup {[resave EXCEPT !.idpInit = mode] : mode \in IDPInitModes}
     \cup {[resave EXCEPT !.proof = proof] : proof \in Proofs}
     \cup {[resave EXCEPT !.iam = grant] : grant \in Grants}
     \cup {[resave EXCEPT !.direct = FALSE], [resave EXCEPT !.sdk = FALSE],
            [resave EXCEPT !.scoped = FALSE], [resave EXCEPT !.shape = FALSE],
            [resave EXCEPT !.pin = FALSE], [resave EXCEPT !.describeGrant = TRUE],
            [resave EXCEPT !.profile = "second", !.proposed = SecondProvider],
            [resave EXCEPT !.profile = "second"],
            [resave EXCEPT !.proposed.issuer = "issuerB"],
            [resave EXCEPT !.proposed.redirect = "targetB"],
            [resave EXCEPT !.proposed.certificate = "pinB"],
            [resave EXCEPT !.proposed.expiry = "untilB"],
            [resave EXCEPT !.proposed.mapping = "none"]}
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
  ELSE IF r.op = "CreateClient" /\ r.providerList \notin {"named", "empty"} THEN "input"
  ELSE IF r.op = "UpdateClient" /\ r.providerList # "named" THEN "input"
  ELSE IF r.op = "ResaveProvider" /\ (r.resaveShape # "complete" \/ r.idpInit = "true") THEN "input"
  ELSE IF r.iam # "exact" THEN "denied"
  ELSE "ok"

UpdateProviderReady(r, row) == r.pin /\ (IF r.profile = "first" THEN row.provider ELSE row.alternate)
FirstAttach(r, row) == row.clients[r.client] = Dormant
PreservesSavedSettings(r, saved) ==
  /\ r.settings.name = saved.name
  /\ r.settings.callbacks = saved.callbacks
  /\ r.settings.scopes = saved.scopes

MatchesEffectiveProvider(proposed, stored) ==
  /\ proposed.issuer = stored.issuer
  /\ proposed.redirect = stored.redirect
  /\ proposed.certificate = stored.certificate
  /\ proposed.expiry = stored.expiry
  /\ proposed.mapping = stored.mapping

ResolveResave(r, row) ==
  LET stored == row.effective[r.profile]
  IN IF stored = None THEN "missing"
     ELSE IF ~row.registered[r.profile] \/ ~r.pin THEN "input"
     ELSE IF ~MatchesEffectiveProvider(r.proposed,stored) THEN "input"
     ELSE "ok"

Resolve(r, row, admitted) ==
  IF admitted # "ok" THEN admitted
  ELSE IF ~row.live THEN "missing"
  ELSE IF r.op = "CreateClient" /\ r.providerList = "empty" THEN
    IF r.commit THEN "ok" ELSE "internal"
  ELSE CASE r.op = "CreateProvider" -> IF row.provider THEN "duplicate" ELSE "ok"
          [] r.op = "CreateClient" -> IF row.provider THEN "ok" ELSE "missing"
          [] r.op = "DescribeProvider" -> IF row.provider THEN "ok" ELSE "missing"
          [] r.op = "ResaveProvider" -> ResolveResave(r,row)
          [] r.op = "UpdateClient" ->
               IF row.clients[r.client] = None \/ ~UpdateProviderReady(r,row) THEN "missing"
               ELSE IF FirstAttach(r,row) /\ ~row.registered[r.profile] THEN "missing"
               ELSE IF FirstAttach(r,row) /\ ~PreservesSavedSettings(r,row.settings[r.client]) THEN "input"
               ELSE IF ~r.commit THEN "internal" ELSE "ok"
          [] OTHER -> IF row.clients[r.client] # None THEN "ok" ELSE "missing"

Projection(r, result) ==
  IF result # "ok" THEN None
  ELSE IF r.op = "ResaveProvider" THEN "provider"
  ELSE IF r.op \in {"CreateProvider","DescribeProvider"} THEN "provider" ELSE "client"

ClientMetadataOps == {"CreateClient", "UpdateClient", "DescribeClient"}
ProviderView(binding) == IF binding = Dormant THEN <<>> ELSE <<binding>>
ClientView(r, row, result) ==
  IF result = "ok" /\ r.op \in ClientMetadataOps THEN
    [selection |-> [pool |-> Local, id |-> r.client, binding |-> row.clients[r.client]],
     settings |-> row.settings[r.client], providers |-> ProviderView(row.clients[r.client])]
  ELSE None

ResaveView(r, row, result) ==
  LET stored == row.effective[r.profile]
  IN IF result = "ok" /\ r.op = "ResaveProvider" /\ stored # None THEN
       [pool |-> Local, name |-> r.profile, kind |-> "SAML",
        redirect |-> stored.redirect, mapping |-> stored.mapping, idpInit |-> FALSE]
     ELSE None

Frame(r, row, result, fresh) ==
  IF result # "ok" THEN row
  ELSE CASE r.op = "CreateProvider" ->
               [row EXCEPT !.provider = TRUE, !.registered["first"] = TRUE, !.revision = fresh]
          [] r.op = "CreateClient" ->
               [row EXCEPT !.clients[Primary] = IF r.providerList = "empty" THEN Dormant ELSE "first",
                           !.revision = fresh]
          [] r.op = "UpdateClient" -> [row EXCEPT !.clients[r.client] = r.profile, !.revision = fresh]
          [] OTHER -> row
SaveSettings(r, row, result, previous) ==
  \* First attach starts from the saved row, not a new copy of the request.
  IF result = "ok" /\ r.op \in {"CreateClient", "UpdateClient"} /\
     ~(r.op = "UpdateClient" /\ FirstAttach(r,previous)) THEN
    [row EXCEPT !.settings[r.client] = r.settings]
  ELSE row
SaveProvider(r, row, result) ==
  IF result = "ok" /\ r.op = "CreateProvider" THEN [row EXCEPT !.effective["first"] = FirstProvider] ELSE row
Install(rows, next) == [rows EXCEPT ![Local] = next]
Init ==
  s \in {[rows |-> [k \in Keys |-> IF k = Local THEN row ELSE Existing(TRUE)],
           count |-> 0, last |-> None, pending |-> None, hosted |-> None] :
         row \in {Blank(TRUE), Existing(FALSE), Existing(TRUE), DormantReady(FALSE), DormantReady(TRUE)}}
Call(r) ==
  /\ s.count < StepLimit
  \* Create allocates one designated fresh slot; no quota or ID generator is modeled.
  /\ (r.op = "CreateClient" => s.rows[Local].clients[Primary] = None)
  /\ LET admitted == Gate(r)
         old == s.rows[Local]
         result == Resolve(r,old,admitted)
         next == SaveProvider(r,SaveSettings(r,Frame(r,old,result,s.count+1),result,old),result)
     IN s' = [s EXCEPT !.rows = Install(s.rows,next), !.count = @ + 1, !.hosted = None,
                       !.last = [input |-> r, prior |-> s.rows, priorPending |-> s.pending, result |-> result,
                                 touched |-> admitted = "ok", output |-> Projection(r,result),
                                 view |-> ClientView(r,next,result), providerView |-> ResaveView(r,next,result)]]
NativeDelete ==
  /\ s.count < StepLimit
  /\ s' = [s EXCEPT !.rows = Install(s.rows,Blank(FALSE)), !.count = @ + 1, !.last = None, !.hosted = None]

\* Keep one ghost copy of the old capture to check that a different live
\* revision cannot re-adopt it. This does not claim a physical pending purge.
HostedBinding(row, id) ==
  LET binding == row.clients[id]
  IN IF binding \in Profiles THEN row.live /\ row.registered[binding] ELSE FALSE
CapturePending ==
  /\ s.count < StepLimit
  /\ LET allowed == HostedBinding(s.rows[Local],Primary)
     IN s' = [s EXCEPT !.count = @ + 1, !.last = None,
                       !.hosted = IF allowed THEN "captured" ELSE "ineligible",
                       !.pending = IF allowed
                                   THEN [pool |-> Local, id |-> Primary, revision |-> s.rows[Local].revision]
                                   ELSE s.pending]
ProbePending ==
  /\ s.count < StepLimit /\ s.pending # None
  /\ LET row == s.rows[s.pending.pool]
         present == HostedBinding(row,s.pending.id)
     IN s' = [s EXCEPT !.count = @ + 1, !.last = None,
                       !.hosted = IF present /\ s.pending.revision = row.revision THEN "current" ELSE "stale"]
Next == (\E r \in Inputs : Call(r)) \/ NativeDelete \/ CapturePending \/ ProbePending \/ UNCHANGED s

TypeOK ==
  /\ s.rows \in [Keys -> Rows] /\ s.count \in 0..StepLimit
  /\ s.pending \in Pending /\ s.hosted \in {None, "captured", "ineligible", "current", "stale"}
  /\ s.last \in {None} \cup [input : R, prior : [Keys -> Rows], priorPending : Pending,
                             result : Replies, touched : BOOLEAN, output : Projections,
                             view : ClientViews, providerView : ProviderViews]
GateOracle(r) ==
  r.enabled /\ r.proof = "verified" /\ r.op \in ConfigOps /\ r.direct /\ r.sdk /\ r.shape /\ r.scoped /\ r.iam = "exact"
  /\ (r.op = "UpdateClient" => r.updateShape = "complete" /\ r.providerList = "named")
  /\ (r.op = "CreateClient" => r.providerList \in {"named", "empty"})
  /\ (r.op = "ResaveProvider" => r.resaveShape = "complete" /\ r.idpInit \in {"omitted","false"})

ExactNativeAdmission == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
  IN /\ w.touched = GateOracle(r)
     /\ (r.proof # "verified" => w.result = "unauthenticated")
     /\ (r.proof = "verified" /\ r.op = "LegacyPool" => w.result = "legacy")
     /\ (r.proof = "verified" /\ r.op # "LegacyPool" /\ (~r.enabled \/ r.op \notin ConfigOps) => w.result = "unsupported")
     /\ (~GateOracle(r) => w.output = None /\ w.view = None /\ s.rows = w.prior)

ProviderListRefusal == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
  IN (r.enabled /\ r.proof = "verified" /\ r.direct /\ r.sdk /\ r.shape /\ r.scoped /\
      ((r.op = "CreateClient" /\ r.providerList \in {"omitted","null"}) \/
       (r.op = "UpdateClient" /\ r.providerList \in {"empty","omitted","null"}))) =>
     w.result = "input"

NativeProjection == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
      row == w.prior[Local]
      successful == GateOracle(r) /\ row.live /\
        (CASE r.op = "CreateProvider" -> ~row.provider
            [] r.op = "DescribeClient" -> row.clients[r.client] # None
            [] OTHER -> row.provider)
  IN /\ (r.op \notin {"UpdateClient","ResaveProvider"} /\ ~(r.op = "CreateClient" /\ r.providerList = "empty") =>
          (w.result = "ok") = successful)
     /\ (GateOracle(r) /\ ~row.live => w.result = "missing")
     /\ IF w.result = "ok"
        THEN w.output = (IF r.op \in {"CreateProvider","DescribeProvider","ResaveProvider"} THEN "provider" ELSE "client")
        ELSE w.output = None

CanonicalFrame == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
      prior == w.prior[Local]
  IN /\ \A key \in Keys \ {Local} : s.rows[key] = w.prior[key]
     /\ s.pending = w.priorPending
     /\ IF w.result = "ok" /\ r.op \in Writes
        THEN CASE r.op = "CreateProvider" ->
                    s.rows[Local] = [prior EXCEPT !.provider = TRUE, !.registered["first"] = TRUE,
                                                !.effective["first"] = FirstProvider, !.revision = s.count]
               [] r.op = "CreateClient" ->
                    s.rows[Local] = [prior EXCEPT !.clients[Primary] = IF r.providerList = "named" THEN "first" ELSE Dormant,
                                                !.settings[Primary] = r.settings, !.revision = s.count]
               [] OTHER -> s.rows[Local] = [prior EXCEPT !.clients[r.client] = r.profile,
                                                        !.settings[r.client] = IF prior.clients[r.client] = Dormant
                                                                              THEN prior.settings[r.client] ELSE r.settings,
                                                        !.revision = s.rows[Local].revision]
        ELSE s.rows = w.prior

DormantCommit == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
      prior == w.prior[Local]
  IN IF r.op # "CreateClient" \/ r.providerList # "empty" \/ ~GateOracle(r) THEN TRUE
     ELSE IF ~prior.live THEN w.result = "missing"
     ELSE IF ~r.commit THEN w.result = "internal"
     ELSE /\ w.result = "ok"
          /\ s.rows[Local].revision = s.count
          /\ s.rows[Local].revision > prior.revision

UpdateCommit == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
      prior == w.prior[Local]
      first == prior.clients[r.client] = Dormant
      matched == prior.live /\ prior.clients[r.client] # None /\ r.pin /\
                 ((r.profile = "first" /\ prior.provider) \/ (r.profile = "second" /\ prior.alternate)) /\
                 (~first \/ prior.registered[r.profile])
  IN IF r.op # "UpdateClient" \/ ~GateOracle(r) THEN TRUE
     ELSE IF ~matched THEN w.result = "missing"
     ELSE IF first /\ r.settings # prior.settings[r.client] THEN w.result = "input"
     ELSE IF ~r.commit THEN w.result = "internal"
     ELSE /\ w.result = "ok"
          /\ s.rows[Local].revision = s.count
          /\ s.rows[Local].revision > prior.revision

ExactClientView == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
      prior == w.prior[Local]
      expected == CASE r.op = "CreateClient" -> IF r.providerList = "empty" THEN Dormant ELSE "first"
                      [] r.op = "UpdateClient" -> r.profile
                      [] OTHER -> prior.clients[r.client]
      saved == IF r.op = "CreateClient" \/ (r.op = "UpdateClient" /\ prior.clients[r.client] # Dormant)
               THEN r.settings ELSE prior.settings[r.client]
  IN IF w.result = "ok" /\ r.op \in ClientMetadataOps
     THEN /\ w.view = [selection |-> [pool |-> Local, id |-> r.client, binding |-> expected],
                      settings |-> saved, providers |-> IF expected \in Profiles THEN <<expected>> ELSE <<>>]
          /\ s.rows[Local].clients[r.client] = expected /\ s.rows[Local].settings[r.client] = saved
     ELSE w.view = None

ExactResaveOutcome == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
      row == w.prior[Local]
      stored == row.effective[r.profile]
  IN IF r.op # "ResaveProvider" THEN TRUE
     ELSE IF ~GateOracle(r) THEN
       /\ w.output = None /\ w.providerView = None
       /\ (r.enabled /\ r.proof = "verified" /\ r.direct /\ r.sdk =>
             IF ~r.shape \/ ~r.scoped \/ r.resaveShape # "complete" \/ r.idpInit = "true"
             THEN w.result = "input" ELSE w.result = "denied")
     ELSE IF ~row.live \/ stored = None THEN w.result = "missing"
     ELSE IF ~row.registered[r.profile] \/ ~r.pin \/ r.proposed # stored THEN w.result = "input"
     ELSE w.result = "ok"

ExactResaveView == IF s.last = None THEN TRUE ELSE
  LET w == s.last
      r == w.input
      stored == w.prior[Local].effective[r.profile]
  IN IF w.result = "ok" /\ r.op = "ResaveProvider" /\ stored # None
     THEN w.providerView = [pool |-> Local, name |-> r.profile, kind |-> "SAML",
                            redirect |-> stored.redirect, mapping |-> stored.mapping, idpInit |-> FALSE]
     ELSE w.providerView = None

HostedCaptureGate == IF s.hosted \notin {"captured","ineligible"} THEN TRUE ELSE
  LET row == s.rows[Local]
      b == row.clients[Primary]
      eligible == IF b \in Profiles THEN row.live /\ row.registered[b] ELSE FALSE
  IN /\ (s.hosted = "captured") = eligible
     /\ IF eligible THEN s.pending = [pool |-> Local, id |-> Primary, revision |-> row.revision]
        ELSE IF s.pending = None THEN TRUE ELSE ~row.live \/ s.pending.revision # row.revision

HostedRevisionFence == IF s.hosted \notin {"current","stale"} THEN TRUE ELSE
  LET old == s.pending
      row == s.rows[Local]
  IN /\ old # None
     /\ (s.hosted = "current") =
        (IF row.clients[old.id] \in Profiles THEN
           old.pool = Local /\ row.live /\ old.revision = row.revision /\ row.registered[row.clients[old.id]]
         ELSE FALSE)
=============================================================================
