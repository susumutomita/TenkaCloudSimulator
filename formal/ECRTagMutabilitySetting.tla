--------------------- MODULE ECRTagMutabilitySetting ---------------------
EXTENDS Naturals
CONSTANT Mutation
VARIABLE s

\* One user intent, two native repository keys, at most one editor restart,
\* view retirement, and one native update or delete/recreate pair per case.
\* A row sequence here is an incarnation label within its full target tuple.
\* This lets two scopes have equal local labels without equating the full
\* identities. Opaque HMAC equality is abstracted to equality of its inputs.
\* This does not refine HTTP, SQLite, React, randomness or cryptography.
Keys == {"east", "west"}
Plain == {"MUTABLE", "IMMUTABLE"}
Modes == Plain \cup {"MUTABLE_WITH_EXCLUSION", "absent"}
Dest(mode) == IF mode = "MUTABLE" THEN "IMMUTABLE" ELSE "MUTABLE"
Row(seq, rev, created, mode, filters) ==
  [seq |-> seq, rev |-> rev, created |-> created, mode |-> mode, filters |-> filters]
Present(r) == r.seq # 0
Editable(r) == Present(r) /\ r.mode \in Plain /\ ~r.filters
Absent == Row(0, 0, 0, "absent", FALSE)
RowType == [seq : 0..2, rev : 0..4, created : 0..2, mode : Modes, filters : BOOLEAN]
Rows == [Keys -> RowType]
Initial(k) == [a \in Keys |->
  IF a = "east" /\ k = "exclusion-mode" THEN Row(1, 1, 1, "MUTABLE_WITH_EXCLUSION", FALSE)
  ELSE IF a = "east" /\ k = "plain-with-filter-field" THEN Row(1, 1, 1, "MUTABLE", TRUE)
  ELSE Row(1, 1, 1, "MUTABLE", FALSE)]

OtherHosts == {"embedding", "battle", "remote", "noauth", "owned-runtime", "invalid-listener", "no-editor"}
BadTransport == {"relay", "handoff", "foreign-peer", "foreign-host", "non-access-server", "other-actor", "cross-site"}
Cases == OtherHosts \cup BadTransport \cup
  {"normal", "wrong-put-origin", "read-iam-denied", "write-iam-denied", "cross-target", "bad-target",
   "no-if-match", "bad-if-match", "bad-mode", "cancel-transaction", "exclusion-mode", "plain-with-filter-field",
   "native-revision", "native-same-value", "native-filtered", "native-delete", "native-recreate", "restart",
   "retire", "lost-private-reply", "wrong-private-reply", "reused-reply-tag", "wrong-native-reply", "lost-native-reply",
   "post-commit-change", "post-commit-recreate"}
Mounted(k) == k \notin OtherHosts
Transport(k, method) ==
  /\ k \notin BadTransport
  /\ method # "PUT" \/ k # "wrong-put-origin"
ReadIAM(k) == k # "read-iam-denied"
WriteIAM(k) == k # "write-iam-denied"
DirectProbe(k) == k \in OtherHosts \cup BadTransport \cup
  {"read-iam-denied", "exclusion-mode", "plain-with-filter-field"}

\* Key is the private editor lifetime, scope includes the operator acting as
\* self, and target includes account/partition/Region/name/ARN consistently.
Version(key, a, r) == [key |-> key, target |-> a, actor |-> "self", seq |-> r.seq, rev |-> r.rev]
NoVersion == [key |-> 0, target |-> "none", actor |-> "none", seq |-> 0, rev |-> 0]
Versions == [key : 0..2, target : Keys \cup {"none"}, actor : {"self", "none"}, seq : 0..2, rev : 0..4]
NoRequest == [tag |-> NoVersion, target |-> "none", want |-> "MUTABLE", epoch |-> 0,
  mounted |-> FALSE, transport |-> FALSE, readIAM |-> FALSE, writeIAM |-> FALSE, shape |-> "none"]
Requests == [tag : Versions, target : Keys \cup {"none"}, want : Modes, epoch : 0..2,
  mounted : BOOLEAN, transport : BOOLEAN, readIAM : BOOLEAN, writeIAM : BOOLEAN,
  shape : {"none", "exact", "bad-target", "no-if-match", "bad-if-match", "bad-mode"}]
Codes == {"none", "stored", "dark", "denied", "invalid", "required", "stale", "read-only", "unavailable"}
Transaction(code, before, after, key) == [code |-> code, before |-> before, after |-> after, key |-> key]
Transactions == [code : Codes, before : Rows, after : Rows, key : 0..2]
Projection(a, r, native) == [target |-> a, created |-> r.created, mode |-> r.mode, plain |-> Editable(r), native |-> native]
NoProjection == Projection("none", Absent, FALSE)
Projections == [target : Keys \cup {"none"}, created : 0..2, mode : Modes, plain : BOOLEAN, native : BOOLEAN]
PrivateReceipt(a, mode, tag, exact) == [target |-> a, mode |-> mode, tag |-> tag, exact |-> exact]
NoPrivateReceipt == PrivateReceipt("none", "absent", NoVersion, FALSE)
PrivateReceipts == [target : Keys \cup {"none"}, mode : Modes, tag : Versions, exact : BOOLEAN]
Phases == {"discover", "listed", "selected", "open", "submitted", "private-reply", "native-read", "done"}
Notices == {"none", "verified", "stale-discard", "discarded", "unconfirmed", "denied", "refused", "read-only"}

Init == \E k \in Cases :
  s = [case |-> k, phase |-> "discover", rows |-> Initial(k), marker |-> FALSE,
       key |-> 1, epoch |-> 1, list |-> NoProjection, issued |-> NoVersion,
       picked |-> Absent, draft |-> NoVersion, request |-> NoRequest,
       tx |-> Transaction("none", Initial(k), Initial(k), 0), private |-> NoPrivateReceipt, accepted |-> FALSE,
       readback |-> NoProjection, notice |-> "none", nativeStep |-> 0]

Discover ==
  /\ s.phase = "discover"
  /\ s' = [s EXCEPT !.phase = "listed", !.list = Projection("east", s.rows["east"], TRUE),
         !.marker = (Mounted(s.case) \/ Mutation = "ExposeDarkHost") /\ Transport(s.case, "GET")]

SelectVersion ==
  LET r == s.rows["east"]
      representable == Editable(r) \/ (Mutation = "IssueFilteredVersion" /\ Present(r))
      eligible == s.marker /\ ReadIAM(s.case) /\ representable
  IN /\ s.phase = "listed"
     /\ s' = [s EXCEPT !.phase = "selected", !.picked = r,
                        !.issued = IF eligible THEN Version(s.key, "east", r) ELSE NoVersion]

\* At open the UI cross-checks the private selection's *plain mode* and the
\* original native selection's canonical identity/createdAt. At commit only
\* the stronger opaque revision can decide row identity or generation.
OpenEdit ==
  LET r == s.rows["east"]
      sameDisplayed == s.list.created = r.created /\ r.mode = s.picked.mode
      eligible == s.issued # NoVersion /\ s.list.plain /\ Editable(r) /\ sameDisplayed
  IN /\ s.phase = "selected"
     /\ s' = [s EXCEPT !.phase = "open", !.draft = IF eligible THEN s.issued ELSE NoVersion]

Submit ==
  LET k == s.case
      a == IF k = "cross-target" THEN "west" ELSE "east"
      shape == IF k \in {"bad-target", "no-if-match", "bad-if-match", "bad-mode"} THEN k ELSE "exact"
      tag == IF k = "no-if-match" THEN NoVersion ELSE s.draft
      req == [tag |-> tag, target |-> a, want |-> IF k = "bad-mode" THEN "MUTABLE_WITH_EXCLUSION" ELSE Dest(s.picked.mode),
              epoch |-> s.epoch, mounted |-> Mounted(k), transport |-> Transport(k, "PUT"),
              readIAM |-> ReadIAM(k), writeIAM |-> WriteIAM(k), shape |-> shape]
  IN /\ s.phase = "open"
     /\ s.draft # NoVersion \/ DirectProbe(k)
     /\ s' = [s EXCEPT !.phase = "submitted", !.request = req, !.draft = NoVersion]

MatchAtTransaction(q, r, key) ==
  /\ Present(r)
  /\ q.tag.key = key \/ Mutation = "IgnoreEditorLifetime"
  /\ q.tag.target = q.target \/ Mutation = "IgnoreTarget"
  /\ q.tag.actor = "self"
  /\ q.tag.seq = r.seq \/ Mutation = "IgnoreIncarnation"
  /\ q.tag.rev = r.rev \/ Mutation = "IgnoreRevision"
NewRow(r, mode) == Row(r.seq, r.rev + 1, r.created, mode, r.filters)
Decide(q, r, key, k) ==
  CASE ~q.mounted /\ Mutation # "RouteOnDarkHost" -> "dark"
    [] ~q.transport /\ Mutation # "IgnoreTransport" -> "denied"
    [] q.shape = "bad-target" -> "invalid"
    [] ~q.readIAM \/ (~q.writeIAM /\ Mutation # "IgnoreWriteIAM") -> "denied"
    [] q.shape \in {"bad-if-match", "bad-mode"} -> "invalid"
    [] q.tag = NoVersion -> "required"
    [] ~MatchAtTransaction(q, r, key) -> "stale"
    [] ~Editable(r) -> "read-only"
    [] k = "cancel-transaction" -> "unavailable"
    [] OTHER -> "stored"

\* Read current identity + revision and write the setting in one transition.
\* The IAM and transport facts belong to this request, not a second read of
\* mutable process-wide policy from under the storage transaction.
Apply ==
  LET q == s.request
      a == q.target
      r == s.rows[a]
      code == Decide(q, r, s.key, s.case)
      b == IF a = "east" THEN "west" ELSE "east"
      writes == code = "stored" \/ (Mutation = "WriteOnStale" /\ code = "stale" /\ Editable(r))
      onlySelected == IF writes THEN [s.rows EXCEPT ![a] = NewRow(r, q.want)] ELSE s.rows
      after == IF writes /\ Mutation = "ChangePeerRow"
               THEN [onlySelected EXCEPT ![b] = NewRow(s.rows[b], s.rows[b].mode)] ELSE onlySelected
  IN /\ s.phase = "submitted"
     /\ s' = [s EXCEPT !.phase = "private-reply", !.rows = after,
         !.tx = Transaction(code, s.rows, after, s.key)]

\* Independent ordinary AWS mutations never consume a private revision or
\* publish a Console receipt. Same-value native writes also advance rev.
DriftCases == {"native-revision", "native-same-value", "native-filtered", "native-delete", "native-recreate"}
AfterCases == {"post-commit-change", "post-commit-recreate"}
NativeStep ==
  LET k == s.case
      r == s.rows["east"]
      n == s.nativeStep
      next == CASE k = "native-revision" -> NewRow(r, Dest(r.mode))
                [] k = "native-same-value" -> NewRow(r, r.mode)
                [] k = "native-filtered" -> Row(r.seq, r.rev + 1, r.created, "MUTABLE_WITH_EXCLUSION", TRUE)
                [] k = "post-commit-change" -> NewRow(r, Dest(r.mode))
                [] n = 0 -> Absent
                [] OTHER -> Row(2, 1, 1, IF k = "post-commit-recreate" THEN s.request.want ELSE "MUTABLE", FALSE)
  IN /\ (k \in DriftCases /\ s.phase \in {"selected", "open", "submitted"}) \/
        (k \in AfterCases /\ s.tx.code = "stored" /\ s.phase \in {"private-reply", "native-read"})
     /\ n = 0 \/ (n = 1 /\ k \in {"native-recreate", "post-commit-recreate"})
     /\ s' = [s EXCEPT !.rows["east"] = next, !.nativeStep = n + 1]

RestartEditor ==
  /\ s.case = "restart" /\ s.key = 1 /\ s.phase \in {"selected", "open", "submitted"}
  /\ s' = [s EXCEPT !.key = 2]

RetireView ==
  /\ s.case = "retire" /\ s.epoch = 1
  /\ s.phase \in {"selected", "open", "submitted", "private-reply", "native-read"}
  /\ s' = [s EXCEPT !.epoch = 2, !.marker = FALSE, !.draft = NoVersion,
                     !.phase = IF s.phase \in {"selected", "open"} THEN "done" ELSE s.phase,
                     !.notice = "none"]

PrivateReply ==
  LET k == s.case
      q == s.request
      a == q.target
      current == s.epoch = q.epoch
      code == s.tx.code
      fresh == Version(s.tx.key, a, s.tx.after[a])
      received == CASE code # "stored" \/ k = "lost-private-reply" -> NoPrivateReceipt
                     [] k = "wrong-private-reply" -> PrivateReceipt(a, q.want, fresh, FALSE)
                     [] k = "reused-reply-tag" -> PrivateReceipt(a, q.want, q.tag, TRUE)
                     [] OTHER -> PrivateReceipt(a, q.want, fresh, TRUE)
      responseOK == received.exact /\ received.target = a /\ received.mode = q.want /\
                    (received.tag # q.tag \/ Mutation = "AcceptReusedReplyTag")
      accepted == current /\ code = "stored" /\ responseOK
      notice == CASE ~current -> "discarded"
                  [] code \in {"stale", "required"} -> "stale-discard"
                  [] code = "denied" -> "denied"
                  [] code = "read-only" -> "read-only"
                  [] code \in {"dark", "invalid"} -> "refused"
                  [] OTHER -> "unconfirmed"
  IN /\ s.phase = "private-reply"
     /\ s' = [s EXCEPT !.private = received, !.accepted = accepted,
         !.phase = IF accepted /\ Mutation # "AckIsVerification" THEN "native-read" ELSE "done",
         !.notice = IF accepted THEN IF Mutation = "AckIsVerification" THEN "verified" ELSE "none" ELSE notice,
         !.draft = IF code = "stale" /\ Mutation = "RetainStaleDraft" THEN s.request.tag ELSE NoVersion]

ObserveNative ==
  LET a == s.request.target
      reply == CASE s.case = "lost-native-reply" -> NoProjection
                 [] s.case = "wrong-native-reply" -> Projection("west", s.rows["west"], TRUE)
                 [] OTHER -> Projection(a, s.rows[a], TRUE)
      good == reply.native /\ reply.target = a /\ reply.created = s.list.created /\ reply.plain /\ reply.mode = s.request.want
      current == s.request.epoch = s.epoch
      publish == (good \/ Mutation = "AcceptWrongReadback") /\ (current \/ Mutation = "PublishRetiredView")
  IN /\ s.phase = "native-read"
     /\ s' = [s EXCEPT !.phase = "done", !.readback = reply,
          !.notice = IF publish THEN "verified" ELSE IF current THEN "unconfirmed" ELSE "discarded"]

Next == Discover \/ SelectVersion \/ OpenEdit \/ Submit \/ Apply \/ NativeStep \/ RestartEditor \/
        RetireView \/ PrivateReply \/ ObserveNative
Spec == Init /\ [][Next]_s

TypeOK ==
  /\ s.phase \in Phases /\ s.case \in Cases /\ s.rows \in Rows /\ s.marker \in BOOLEAN
  /\ s.key \in 1..2 /\ s.epoch \in 1..2 /\ s.nativeStep \in 0..2
  /\ s.issued \in Versions /\ s.draft \in Versions /\ s.request \in Requests /\ s.tx \in Transactions
  /\ s.picked \in RowType /\ s.private \in PrivateReceipts
  /\ s.readback \in Projections /\ s.list \in Projections /\ s.accepted \in BOOLEAN /\ s.notice \in Notices
DarkHostRemainsDark ==
  /\ s.marker => s.case \notin OtherHosts /\ s.case \notin BadTransport
  /\ s.case \in OtherHosts => s.issued = NoVersion /\ s.tx.code \in {"none", "dark"}
OnlyPlainSelection == s.issued # NoVersion =>
  s.picked.seq > 0 /\ s.picked.mode \in Plain /\ ~s.picked.filters /\ s.case # "read-iam-denied"
RequestAllowed == s.tx.code = "stored" =>
  /\ s.request.mounted /\ s.request.transport /\ s.request.readIAM /\ s.request.writeIAM
  /\ s.request.shape = "exact" /\ s.request.want \in Plain /\ s.case # "cancel-transaction"
CurrentExactVersion == s.tx.code = "stored" =>
  LET t == s.request.tag
      a == s.request.target
      r == s.tx.before[a]
  IN /\ t = s.issued /\ r.seq > 0 /\ r.mode \in Plain /\ ~r.filters
     /\ <<t.key, t.actor, t.target, t.seq, t.rev>> = <<s.tx.key, "self", a, r.seq, r.rev>>
AtomicWriteOnlyOneSetting == s.tx.code = "stored" =>
  LET a == s.request.target
      r == s.tx.before[a]
  IN s.tx.after = [s.tx.before EXCEPT ![a] =
       [r EXCEPT !.mode = s.request.want, !.rev = r.rev + 1]]
NoWritesOnRefusal ==
  /\ s.tx.code # "stored" => s.tx.after = s.tx.before
  /\ s.tx.code \notin {"none", "stored"} => s.rows = s.tx.before
StaleDiscardsDraft ==
  /\ (s.phase \in {"submitted", "private-reply", "native-read", "done"} /\ s.request.target # "none") => s.draft = NoVersion
  /\ (s.phase = "done" /\ s.request.target # "none" /\ s.tx.code = "stale" /\ s.request.epoch = s.epoch) =>
      s.notice = "stale-discard"
PrivateReceiptIsFresh == s.accepted =>
  LET a == s.request.target
      p == s.private
  IN /\ s.tx.code = "stored" /\ p.exact /\ p.target = a /\ p.mode = s.request.want
     /\ p.tag # s.request.tag /\ p.tag = Version(s.tx.key, a, s.tx.after[a])
VerifiedNeedsPrivateAndNative == s.notice = "verified" =>
  /\ s.tx.code = "stored" /\ s.accepted
  /\ s.readback.native /\ s.readback.target = s.request.target /\ s.readback.created = s.list.created
  /\ s.readback.plain /\ s.readback.mode = s.request.want
CurrentViewOnly == s.notice = "verified" => s.request.epoch = s.epoch

\* These are reachability witnesses, NOT baseline invariants. Running one as
\* an invariant must give a counterexample to its negation from a sound model.
NoSuccessfulSaveWitness == ~(s.case = "normal" /\ s.notice = "verified")
NoStaleRecreationWitness == ~(s.case = "native-recreate" /\ s.nativeStep = 2 /\ s.notice = "stale-discard")
NoPostWriteChurnWitness == ~(s.case = "post-commit-change" /\ s.nativeStep = 1 /\ s.notice = "unconfirmed" /\ s.tx.code = "stored")
NoObservableOnlyReceiptWitness == ~(s.case = "post-commit-recreate" /\ s.nativeStep = 2 /\ s.notice = "verified" /\ s.rows["east"].seq = 2)
NoRetiredCommitWitness == ~(s.case = "retire" /\ s.epoch = 2 /\ s.tx.code = "stored" /\ s.notice = "discarded")
===========================================================================
