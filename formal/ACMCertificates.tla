------------------------- MODULE ACMCertificates -------------------------
EXTENDS Naturals
VARIABLES auth, cert, key, signed, checked, out, got, prior, permit, last
vars == <<auth,cert,key,signed,checked,out,got,prior,permit,last>>
Decisions == {"allow","deny","implicit"}
Core == [cert |-> cert, key |-> key]
Granted(d) == d="allow"
NoCheck == [match |-> TRUE, valid |-> TRUE, encrypted |-> FALSE]

\* One certificate. The authority is another service whose state changes at any time.
Init == /\ auth \in {"absent","pending","active","disabled"}
        /\ cert="none" /\ key="none" /\ signed="none" /\ checked=NoCheck
        /\ out="none" /\ got=FALSE /\ prior=Core /\ permit=TRUE /\ last="none"

Frame(op,ok) == /\ prior'=Core /\ permit'=ok /\ last'=op

SetAuthority(a) == /\ auth'=a /\ UNCHANGED <<cert,key,signed,checked,out,got,prior,permit,last>>

CanRequest(withCA) == /\ cert="none" /\ (withCA => auth="active")
Request(withCA,d,durable) ==
  LET doRequest == d="allow" /\ durable /\ CanRequest(withCA)
  IN /\ cert'=IF doRequest THEN (IF withCA THEN "private" ELSE "pendingPublic") ELSE cert
     /\ key'=IF doRequest /\ withCA THEN "held" ELSE key
     /\ signed'=IF doRequest /\ withCA THEN auth ELSE signed
     /\ out'="none" /\ got'=FALSE /\ UNCHANGED <<auth,checked>>
     /\ Frame("request", Granted(d) /\ durable /\ CanRequest(withCA))

CanImport(m,v,e) == cert="none" /\ m /\ v /\ ~e
Import(m,v,e,d,durable) ==
  LET doImport == d="allow" /\ durable /\ CanImport(m,v,e)
  IN /\ cert'=IF doImport THEN "imported" ELSE cert
     /\ key'=IF doImport THEN "held" ELSE key
     /\ checked'=IF doImport THEN [match |-> m, valid |-> v, encrypted |-> e] ELSE checked
     /\ out'="none" /\ got'=FALSE /\ UNCHANGED <<auth,signed>>
     /\ Frame("import", Granted(d) /\ durable /\ CanImport(m,v,e))

CanGet == cert \in {"private","imported"}
Get(d) ==
  /\ got'=(d="allow" /\ CanGet)
  /\ out'="none" /\ UNCHANGED <<auth,cert,key,signed,checked>>
  /\ Frame("get", Granted(d) /\ CanGet)

CanExport(p) == cert="private" /\ p
Export(p,d) ==
  /\ out'=IF d="allow" /\ CanExport(p) THEN "encrypted" ELSE "none"
  /\ got'=FALSE /\ UNCHANGED <<auth,cert,key,signed,checked>>
  /\ Frame("export", Granted(d) /\ CanExport(p))

CanDelete == cert # "none"
Delete(d,durable) ==
  LET doDelete == d="allow" /\ durable /\ CanDelete
  IN /\ cert'=IF doDelete THEN "none" ELSE cert
     /\ key'=IF doDelete THEN "none" ELSE key
     /\ signed'=IF doDelete THEN "none" ELSE signed
     /\ checked'=IF doDelete THEN NoCheck ELSE checked
     /\ out'="none" /\ got'=FALSE /\ UNCHANGED auth
     /\ Frame("delete", Granted(d) /\ durable /\ CanDelete)

Next == \/ \E a \in {"absent","pending","active","disabled"} : SetAuthority(a)
        \/ \E w,u \in BOOLEAN, d \in Decisions : Request(w,d,u)
        \/ \E m,v,e,u \in BOOLEAN, d \in Decisions : Import(m,v,e,d,u)
        \/ \E d \in Decisions : Get(d)
        \/ \E p \in BOOLEAN, d \in Decisions : Export(p,d)
        \/ \E d \in Decisions, u \in BOOLEAN : Delete(d,u)
        \/ UNCHANGED vars

TypeOK == /\ auth \in {"absent","pending","active","disabled"}
          /\ cert \in {"none","pendingPublic","private","imported"}
          /\ key \in {"none","held"} /\ signed \in {"none","active","pending","disabled","absent"}
          /\ out \in {"none","encrypted","plain"} /\ got \in BOOLEAN /\ permit \in BOOLEAN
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
=============================================================================
