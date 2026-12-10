------------------------ MODULE ShieldProtectionGroups ------------------------
EXTENDS Naturals, FiniteSets
VARIABLES sub, auto, prot, gp, pat, rtype, mem, ok, prior, lastDel, autoFrom, native, bad, changedUnder
vars == <<sub,auto,prot,gp,pat,rtype,mem,ok,prior,lastDel,autoFrom,native,bad,changedUnder>>
Res == {"r1","r2"}
Native0 == Res
TypeOf(r) == IF r="r2" THEN "zone" ELSE "cloudfront"
Types == {"cloudfront","zone"}
Patterns == {"ALL","TYPE","ARB"}
Active == {"locked","window"}
Snapshot == [sub |-> sub, auto |-> auto, prot |-> prot, gp |-> gp, pat |-> pat, rtype |-> rtype, mem |-> mem, native |-> native, bad |-> bad]

Init == /\ sub="none" /\ auto=TRUE /\ prot={} /\ gp=FALSE /\ pat="ALL" /\ rtype="cloudfront" /\ mem={}
        /\ ok=TRUE /\ lastDel="none" /\ autoFrom="none" /\ native=Native0 /\ bad=FALSE /\ prior=Snapshot
        /\ changedUnder="never"

\* A request is applied only when IAM permits it and its own rules hold.
Apply(permit,valid) == permit /\ valid

\* The members of the group are computed from the protections that exist.
Computed == IF ~gp THEN {}
            ELSE CASE pat="ALL" -> prot
                   [] pat="TYPE" -> {r \in prot : TypeOf(r)=rtype}
                   [] OTHER -> mem \cap prot

\* changedUnder records the subscription state under which the last accepted
\* creation or change of a protection or a group was applied. prior keeps the
\* snapshot before a refused request, which RefusedFrame compares; after an
\* accepted request prior holds the snapshot after it, as Tick and Vanish do.
Request(accepted,nsub,nauto,nprot,ngp,npat,nrtype,nmem,nDel,nAutoFrom,nChangedUnder) ==
  /\ native'=native /\ bad'=(bad \/ ((nprot \ prot) \ native # {}))
  /\ ok'=accepted
  /\ sub'=nsub /\ auto'=nauto /\ prot'=nprot /\ gp'=ngp /\ pat'=npat /\ rtype'=nrtype /\ mem'=nmem
  /\ lastDel'=nDel /\ autoFrom'=nAutoFrom /\ changedUnder'=nChangedUnder
  /\ prior'=IF accepted THEN Snapshot' ELSE Snapshot

\* CreateSubscription replaces a subscription whose term ended.
Subscribe(permit) ==
  LET valid == sub \in {"none","over"}
  IN Request(permit /\ valid, IF Apply(permit,valid) THEN "locked" ELSE sub, IF Apply(permit,valid) THEN TRUE ELSE auto,
             IF Apply(permit,valid) THEN {} ELSE prot, IF Apply(permit,valid) THEN FALSE ELSE gp, pat, rtype,
             IF Apply(permit,valid) THEN {} ELSE mem, lastDel, autoFrom, changedUnder)

\* CreateProtection needs an active subscription and a resource in a native store.
Protect(r,permit) ==
  LET valid == sub \in Active /\ r \in native /\ r \notin prot
  IN Request(permit /\ valid, sub, auto, IF Apply(permit,valid) THEN prot \cup {r} ELSE prot, gp, pat, rtype, mem, lastDel, autoFrom,
             IF Apply(permit,valid) THEN sub ELSE changedUnder)
Unprotect(r,permit) ==
  LET valid == r \in prot
  IN Request(permit /\ valid, sub, auto, IF Apply(permit,valid) THEN prot \ {r} ELSE prot, gp, pat, rtype, mem, lastDel, autoFrom, changedUnder)

\* Members belong to ARBITRARY groups and the type to BY_RESOURCE_TYPE groups only.
Shape(p,t,m) == IF p="ARB" THEN m # {} ELSE m = {}
SetGroup(p,t,m,permit,creating) ==
  LET valid == sub \in Active /\ Shape(p,t,m) /\ (IF creating THEN ~gp ELSE gp)
  IN Request(permit /\ valid, sub, auto, prot, IF Apply(permit,valid) THEN TRUE ELSE gp, IF Apply(permit,valid) THEN p ELSE pat,
             IF Apply(permit,valid) THEN t ELSE rtype, IF Apply(permit,valid) THEN m ELSE mem, lastDel, autoFrom,
             IF Apply(permit,valid) THEN sub ELSE changedUnder)
DropGroup(permit) ==
  LET valid == gp
  IN Request(permit /\ valid, sub, auto, prot, IF Apply(permit,valid) THEN FALSE ELSE gp, pat, rtype, mem, lastDel, autoFrom, changedUnder)

\* UpdateSubscription changes AutoRenew only in the last 30 days of the term.
SetAuto(a,permit) ==
  LET valid == sub="window"
  IN Request(permit /\ valid, sub, IF Apply(permit,valid) THEN a ELSE auto, prot, gp, pat, rtype, mem, lastDel,
             IF Apply(permit,valid) THEN sub ELSE autoFrom, changedUnder)

\* DeleteSubscription needs the completed commitment and removes everything under it.
DropSubscription(permit) ==
  LET valid == sub="over"
  IN Request(permit /\ valid, IF Apply(permit,valid) THEN "none" ELSE sub, auto, IF Apply(permit,valid) THEN {} ELSE prot,
             IF Apply(permit,valid) THEN FALSE ELSE gp, pat, rtype, IF Apply(permit,valid) THEN {} ELSE mem,
             IF Apply(permit,valid) THEN sub ELSE lastDel, autoFrom, changedUnder)

\* The engine clock moves the term on; an auto-renewing term starts again.
Tick == /\ sub \in {"locked","window"}
        /\ sub' = CASE sub="locked" -> "window" [] auto -> "locked" [] OTHER -> "over"
        /\ UNCHANGED <<auto,prot,gp,pat,rtype,mem,lastDel,autoFrom,native,bad,changedUnder>>
        /\ ok'=TRUE /\ prior'=Snapshot'

\* A resource is deleted from its native store; protections of it stay.
Vanish(r) == /\ native'=native \ {r}
             /\ UNCHANGED <<sub,auto,prot,gp,pat,rtype,mem,lastDel,autoFrom,bad,changedUnder>>
             /\ ok'=TRUE /\ prior'=Snapshot'

Next == \/ \E r \in Res : Vanish(r)
        \/ \E permit \in BOOLEAN : Subscribe(permit) \/ DropGroup(permit) \/ DropSubscription(permit)
        \/ \E r \in Res, permit \in BOOLEAN : Protect(r,permit) \/ Unprotect(r,permit)
        \/ \E p \in Patterns, t \in Types, m \in SUBSET Res, permit,c \in BOOLEAN : SetGroup(p,t,m,permit,c)
        \/ \E a,permit \in BOOLEAN : SetAuto(a,permit)
        \/ Tick

TypeOK == /\ sub \in {"none","locked","window","over"} /\ auto \in BOOLEAN /\ prot \subseteq Res /\ gp \in BOOLEAN
          /\ pat \in Patterns /\ rtype \in Types /\ mem \subseteq Res /\ ok \in BOOLEAN
          /\ native \subseteq Res /\ bad \in BOOLEAN /\ lastDel \in {"none","over","locked","window"} /\ autoFrom \in {"none","locked","window","over"}
          /\ changedUnder \in {"never","none","locked","window","over"}
ProtectionsNeedSubscription == sub \in {"none"} => (prot={} /\ ~gp)
CreatedOnlyForExisting == ~bad
MembersAreProtected == Computed \subseteq prot /\ (pat="ARB" => Computed \subseteq mem)
DeletedOnlyAfterTerm == lastDel \in {"none","over"}
AutoRenewOnlyInWindow == autoFrom \in {"none","window"}
RefusedFrame == ~ok => (prior = Snapshot)
\* A protection or group is created or changed only while the term is in force,
\* including after it ended without renewal and before DeleteSubscription.
ChangedOnlyWhileActive == changedUnder \in {"never"} \cup Active
=============================================================================
