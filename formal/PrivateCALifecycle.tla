------------------------- MODULE PrivateCALifecycle -------------------------
EXTENDS Naturals, FiniteSets
CONSTANT MaxSerial
VARIABLES kind, legacy, status, key, installed, certs, revoked, marked, prior, permit, last
vars == <<kind,legacy,status,key,installed,certs,revoked,marked,prior,permit,last>>
Serials == 1..MaxSerial
Templates == {"root","subordinate","endEntity"}
Decisions == {"allow","deny","implicit"}
Presented == {"ownSelfSigned","ownChained","ownUnverified","otherKey","notAuthority"}
Core == [status |-> status, key |-> key, installed |-> installed, certs |-> certs, revoked |-> revoked]
Issued == {c.serial : c \in certs}
Granted(d) == d="allow"

\* A legacy authority was stored by a version that generated no key pair.
Init == /\ kind \in {"root","subordinate"} /\ legacy \in BOOLEAN
        /\ status=IF legacy THEN "pending" ELSE "absent"
        /\ key="none" /\ installed="none" /\ certs={} /\ revoked={} /\ marked={}
        /\ prior=Core /\ permit=TRUE /\ last="none"

CanIssue(t,n,own,proven) ==
  /\ key="held" /\ proven /\ n \notin Issued
  /\ IF t="root" THEN kind="root" /\ status="pending" /\ installed="none" /\ own
                 ELSE status="active"
CanImport(p) ==
  /\ key="held" /\ status="pending" /\ installed="none"
  /\ p=IF kind="root" THEN "ownSelfSigned" ELSE "ownChained"
CanRevoke(n) ==
  /\ status="active" /\ n \notin revoked
  /\ \E c \in certs : c.serial=n /\ c.template \in {"subordinate","endEntity"}
CanSet(next) == status \in {"active","disabled"} /\ next # status
CanDelete == status \in {"pending","disabled"}

Frame(op,ok) == /\ prior'=Core /\ permit'=ok /\ last'=op /\ UNCHANGED <<kind,legacy>>

Create(d,supported,durable) ==
  LET doCreate == d="allow" /\ supported /\ durable
  IN /\ status="absent"
     /\ status'=IF doCreate THEN "pending" ELSE status
     /\ key'=IF doCreate THEN "held" ELSE key
     /\ UNCHANGED <<installed,certs,revoked,marked>>
     /\ Frame("create", Granted(d) /\ supported /\ durable)

Issue(t,n,d,own,proven,durable) ==
  LET doIssue == d="allow" /\ durable /\ CanIssue(t,n,own,proven)
      signed == [serial |-> n, template |-> t, at |-> status, own |-> own, proven |-> proven]
  IN /\ status \in {"pending","active","disabled"}
     /\ certs'=IF doIssue THEN certs \cup {signed} ELSE certs
     /\ UNCHANGED <<status,key,installed,revoked,marked>>
     /\ Frame("issue", Granted(d) /\ durable /\ CanIssue(t,n,own,proven))

Import(p,d,durable) ==
  LET doImport == d="allow" /\ durable /\ CanImport(p)
  IN /\ status \in {"pending","active","disabled"}
     /\ status'=IF doImport THEN "active" ELSE status
     /\ installed'=IF doImport THEN p ELSE installed
     /\ UNCHANGED <<key,certs,revoked,marked>>
     /\ Frame("import", Granted(d) /\ durable /\ CanImport(p))

Revoke(n,d,durable) ==
  LET doRevoke == d="allow" /\ durable /\ CanRevoke(n)
  IN /\ status \in {"pending","active","disabled"}
     /\ revoked'=IF doRevoke THEN revoked \cup {n} ELSE revoked
     /\ marked'=IF doRevoke THEN marked \cup {n} ELSE marked
     /\ UNCHANGED <<status,key,installed,certs>>
     /\ Frame("revoke", Granted(d) /\ durable /\ CanRevoke(n))

SetStatus(next,d,durable) ==
  LET doUpdate == d="allow" /\ durable /\ CanSet(next)
  IN /\ status \in {"pending","active","disabled"}
     /\ status'=IF doUpdate THEN next ELSE status
     /\ UNCHANGED <<key,installed,certs,revoked,marked>>
     /\ Frame("update", Granted(d) /\ durable /\ CanSet(next))

Delete(d,durable) ==
  LET doDelete == d="allow" /\ durable /\ CanDelete
  IN /\ status \in {"pending","active","disabled"}
     /\ status'=IF doDelete THEN "gone" ELSE status
     /\ key'=IF doDelete THEN "none" ELSE key
     /\ installed'=IF doDelete THEN "none" ELSE installed
     /\ certs'=IF doDelete THEN {} ELSE certs
     /\ revoked'=IF doDelete THEN {} ELSE revoked
     /\ UNCHANGED marked
     /\ Frame("delete", Granted(d) /\ durable /\ CanDelete)

Next == \/ \E d \in Decisions, s,u \in BOOLEAN : Create(d,s,u)
        \/ \E t \in Templates, n \in Serials, d \in Decisions, o,p,u \in BOOLEAN : Issue(t,n,d,o,p,u)
        \/ \E p \in Presented, d \in Decisions, u \in BOOLEAN : Import(p,d,u)
        \/ \E n \in Serials, d \in Decisions, u \in BOOLEAN : Revoke(n,d,u)
        \/ \E s \in {"active","disabled"}, d \in Decisions, u \in BOOLEAN : SetStatus(s,d,u)
        \/ \E d \in Decisions, u \in BOOLEAN : Delete(d,u)
        \/ UNCHANGED vars

TypeOK == /\ kind \in {"root","subordinate"} /\ legacy \in BOOLEAN /\ permit \in BOOLEAN
          /\ status \in {"absent","pending","active","disabled","gone"}
          /\ key \in {"none","held"} /\ installed \in Presented \cup {"none"}
          /\ Issued \subseteq Serials /\ revoked \subseteq Serials /\ marked \subseteq Serials
\* Only an ACTIVE authority signs for others.
ActiveIssuer == \A c \in certs : c.template # "root" => c.at="active"
\* The one exception: a root that holds no certificate yet signs its own request.
RootSelfIssue == \A c \in certs : c.template="root" => (kind="root" /\ c.at="pending" /\ c.own)
ProvenRequester == \A c \in certs : c.proven
UniqueSerials == Cardinality(Issued)=Cardinality(certs)
\* An authority is ACTIVE or DISABLED exactly when it holds a certificate of its own key.
ActiveOwnsCertificate ==
  /\ (status \in {"active","disabled"}) = (installed # "none")
  /\ installed # "none" => installed=(IF kind="root" THEN "ownSelfSigned" ELSE "ownChained")
RevokedStays == status # "gone" => marked \subseteq revoked
RevokedWereIssued == \A n \in revoked : \E c \in certs : c.serial=n /\ c.template # "root"
RevokeFrame == (last="revoke" /\ permit) =>
                 (prior.status="active" /\ Cardinality(revoked)=Cardinality(prior.revoked)+1)
DeleteRemovesKey == status \in {"absent","gone"} =>
                      (key="none" /\ installed="none" /\ certs={} /\ revoked={})
DeleteOnlyInactive == (last="delete" /\ permit) => prior.status # "active"
LegacyNeverSigns == legacy => (key="none" /\ certs={} /\ installed="none" /\ status \in {"pending","gone"})
RefusalFrame == ~permit => Core=prior
=============================================================================
