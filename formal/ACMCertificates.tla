------------------------- MODULE ACMCertificates -------------------------
EXTENDS Naturals
VARIABLES auth, cert, key, signed, checked, out, got, prior, permit, last, exported, revoked, gen
vars == <<auth,cert,key,signed,checked,out,got,prior,permit,last,exported,revoked,gen>>
Decisions == {"allow","deny","implicit"}
Core == [cert |-> cert, key |-> key, exported |-> exported, revoked |-> revoked, gen |-> gen]
MaxRenewals == 2
Granted(d) == d="allow"
NoCheck == [match |-> TRUE, valid |-> TRUE, encrypted |-> FALSE]

\* One certificate. The authority is another service whose state changes at any time.
Init == /\ auth \in {"absent","pending","active","disabled"}
        /\ cert="none" /\ key="none" /\ signed="none" /\ checked=NoCheck
        /\ exported=FALSE /\ revoked=FALSE /\ gen=0
        /\ out="none" /\ got=FALSE /\ prior=Core /\ permit=TRUE /\ last="none"

Frame(op,ok) == /\ prior'=Core /\ permit'=ok /\ last'=op

SetAuthority(a) == /\ auth'=a /\ UNCHANGED <<cert,key,signed,checked,out,got,prior,permit,last,exported,revoked,gen>>
Fresh(do) == /\ exported'=(IF do THEN FALSE ELSE exported)
             /\ revoked'=(IF do THEN FALSE ELSE revoked)
             /\ gen'=(IF do THEN 0 ELSE gen)

CanRequest(withCA) == /\ cert="none" /\ (withCA => auth="active")
Request(withCA,d,durable) ==
  LET doRequest == d="allow" /\ durable /\ CanRequest(withCA)
  IN /\ cert'=IF doRequest THEN (IF withCA THEN "private" ELSE "pendingPublic") ELSE cert
     /\ key'=IF doRequest /\ withCA THEN "held" ELSE key
     /\ signed'=IF doRequest /\ withCA THEN auth ELSE signed
     /\ out'="none" /\ got'=FALSE /\ UNCHANGED <<auth,checked>> /\ Fresh(doRequest)
     /\ Frame("request", Granted(d) /\ durable /\ CanRequest(withCA))

CanImport(m,v,e) == cert="none" /\ m /\ v /\ ~e
Import(m,v,e,d,durable) ==
  LET doImport == d="allow" /\ durable /\ CanImport(m,v,e)
  IN /\ cert'=IF doImport THEN "imported" ELSE cert
     /\ key'=IF doImport THEN "held" ELSE key
     /\ checked'=IF doImport THEN [match |-> m, valid |-> v, encrypted |-> e] ELSE checked
     /\ out'="none" /\ got'=FALSE /\ UNCHANGED <<auth,signed>> /\ Fresh(doImport)
     /\ Frame("import", Granted(d) /\ durable /\ CanImport(m,v,e))

CanGet == cert \in {"private","imported"}
Get(d) ==
  /\ got'=(d="allow" /\ CanGet)
  /\ out'="none" /\ UNCHANGED <<auth,cert,key,signed,checked,exported,revoked,gen>>
  /\ Frame("get", Granted(d) /\ CanGet)

CanExport(p) == cert="private" /\ p /\ ~revoked
Export(p,d) ==
  /\ out'=IF d="allow" /\ CanExport(p) THEN "encrypted" ELSE "none"
  /\ exported'=(exported \/ (d="allow" /\ CanExport(p)))
  /\ got'=FALSE /\ UNCHANGED <<auth,cert,key,signed,checked,revoked,gen>>
  /\ Frame("export", Granted(d) /\ CanExport(p))

CanDelete == cert # "none"
Delete(d,durable) ==
  LET doDelete == d="allow" /\ durable /\ CanDelete
  IN /\ cert'=IF doDelete THEN "none" ELSE cert
     /\ key'=IF doDelete THEN "none" ELSE key
     /\ signed'=IF doDelete THEN "none" ELSE signed
     /\ checked'=IF doDelete THEN NoCheck ELSE checked
     /\ out'="none" /\ got'=FALSE /\ UNCHANGED auth /\ Fresh(doDelete)
     /\ Frame("delete", Granted(d) /\ durable /\ CanDelete)

\* RenewCertificate re-signs an exported, unrevoked private certificate with a
\* new key while its authority is ACTIVE; RevokeCertificate needs an export.
CanRenew == cert="private" /\ exported /\ ~revoked /\ auth="active" /\ gen<MaxRenewals
Renew(d,durable) ==
  LET doRenew == d="allow" /\ durable /\ CanRenew
  IN /\ gen'=IF doRenew THEN gen+1 ELSE gen
     /\ signed'=IF doRenew THEN auth ELSE signed
     /\ out'="none" /\ got'=FALSE /\ UNCHANGED <<auth,cert,key,checked,exported,revoked>>
     /\ Frame("renew", Granted(d) /\ durable /\ CanRenew)

CanRevoke == cert="private" /\ exported /\ ~revoked
Revoke(d,durable) ==
  LET doRevoke == d="allow" /\ durable /\ CanRevoke
  IN /\ revoked'=(revoked \/ doRevoke)
     /\ out'="none" /\ got'=FALSE /\ UNCHANGED <<auth,cert,key,signed,checked,exported,gen>>
     /\ Frame("revoke", Granted(d) /\ durable /\ CanRevoke)

Next == \/ \E a \in {"absent","pending","active","disabled"} : SetAuthority(a)
        \/ \E w,u \in BOOLEAN, d \in Decisions : Request(w,d,u)
        \/ \E m,v,e,u \in BOOLEAN, d \in Decisions : Import(m,v,e,d,u)
        \/ \E d \in Decisions : Get(d)
        \/ \E p \in BOOLEAN, d \in Decisions : Export(p,d)
        \/ \E d \in Decisions, u \in BOOLEAN : Delete(d,u)
        \/ \E d \in Decisions, u \in BOOLEAN : Renew(d,u)
        \/ \E d \in Decisions, u \in BOOLEAN : Revoke(d,u)
        \/ UNCHANGED vars

TypeOK == /\ auth \in {"absent","pending","active","disabled"}
          /\ cert \in {"none","pendingPublic","private","imported"}
          /\ key \in {"none","held"} /\ signed \in {"none","active","pending","disabled","absent"}
          /\ out \in {"none","encrypted","plain"} /\ got \in BOOLEAN /\ permit \in BOOLEAN
          /\ exported \in BOOLEAN /\ revoked \in BOOLEAN /\ gen \in 0..MaxRenewals
\* A certificate holds a key exactly when it was issued or imported.
KeyIffIssued == (key="held") = (cert \in {"private","imported"})
\* A private certificate was signed while its authority was ACTIVE.
PrivateNeedsActiveAuthority == cert="private" => signed="active"
\* A public request has no authority, so nothing signs it and nothing is exported.
PublicNeverIssued == cert="pendingPublic" => (key="none" /\ signed="none")
ImportChecked == cert="imported" => (checked.match /\ checked.valid /\ ~checked.encrypted)
GetOnlyIssued == got => cert \in {"private","imported"}
ExportOnlyPrivate == out # "none" => (cert="private" /\ out="encrypted")
DeleteRemovesKey == cert="none" => (key="none" /\ signed="none")
RefusalFrame == ~permit => Core=prior
\* Only an exported certificate is renewed or revoked.
RenewOnlyExported == gen>0 => exported
RevokeOnlyExported == revoked => exported
\* A renewal never follows a revocation; PrivateNeedsActiveAuthority also
\* covers the authority that signs a renewal.
NoRenewAfterRevoke == (last="renew" /\ permit) => ~prior.revoked
\* A revoked certificate's key is never exported again.
ExportNeverRevoked == out # "none" => ~revoked
=============================================================================
