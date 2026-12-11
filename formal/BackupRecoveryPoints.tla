------------------------- MODULE BackupRecoveryPoints -------------------------
EXTENDS Naturals
\* AWS Backup recovery points of a Timestream table in two Regions: a backup
\* copies the table, retention is evaluated against the clock on read, a
\* restore writes the copy into a new table or fails without change, and a
\* vault holding a retained recovery point cannot be deleted. Each step
\* records which state it changed, so the frame properties compare real
\* before and after states without storing the previous state.
Regions == {"r1","r2"}
Values == {0,1}
MaxClock == 1
None == 9   \* no table, nothing shown
Never == 99 \* no DeleteAt
Empty == [live |-> FALSE, data |-> 0, del |-> Never]
VARIABLES src, dst, rp, vault, taken, clock, last, shown
vars == <<src,dst,rp,vault,taken,clock,last,shown>>

Visible(r) == rp[r].live /\ (rp[r].del = Never \/ clock < rp[r].del)
\* Every write of a Region first removes its recovery point once retention ended.
Purged(r) == [rp EXCEPT ![r] = IF Visible(r) THEN rp[r] ELSE Empty]
Other(r) == CHOOSE o \in Regions : o # r

Init == /\ src = [r \in Regions |-> 0] /\ dst = [r \in Regions |-> None]
        /\ rp = [r \in Regions |-> Empty] /\ vault = [r \in Regions |-> TRUE]
        /\ taken = [r \in Regions |-> 0] /\ clock = 0 /\ shown = None
        /\ last = [kind |-> "init", region |-> "r1", allowed |-> TRUE, ok |-> TRUE, tables |-> FALSE, any |-> FALSE, other |-> FALSE]

\* Done must follow the assignments of a step: it reads their primed values.
Done(kind,r,allowed,ok) ==
  LET o == Other(r) IN
  last' = [kind |-> kind, region |-> r, allowed |-> allowed, ok |-> ok,
           tables |-> src' # src \/ dst' # dst,
           any |-> src' # src \/ dst' # dst \/ rp' # rp \/ vault' # vault,
           other |-> src'[o] # src[o] \/ dst'[o] # dst[o] \/ rp'[o] # rp[o] \/ vault'[o] # vault[o]]

Write(r,v) == /\ src' = [src EXCEPT ![r] = v] /\ shown' = None /\ UNCHANGED <<dst,rp,vault,taken,clock>>
              /\ Done("write",r,TRUE,TRUE)

Backup(r,ttl,allowed) ==
  LET ok == vault[r] /\ allowed /\ ~Visible(r)
      point == [live |-> TRUE, data |-> src[r], del |-> IF ttl = Never THEN Never ELSE clock + ttl]
  IN /\ rp' = IF ok THEN [rp EXCEPT ![r] = point] ELSE rp
     /\ taken' = IF ok THEN [taken EXCEPT ![r] = src[r]] ELSE taken
     /\ shown' = None /\ UNCHANGED <<src,dst,vault,clock>> /\ Done("backup",r,allowed,ok)

Restore(r,allowed) ==
  LET ran == allowed /\ Visible(r)
      ok == ran /\ dst[r] = None
  IN /\ dst' = IF ok THEN [dst EXCEPT ![r] = rp[r].data] ELSE dst
     /\ rp' = IF ran THEN Purged(r) ELSE rp
     /\ shown' = None /\ UNCHANGED <<src,vault,taken,clock>> /\ Done("restore",r,allowed,ok)

DeletePoint(r,allowed) ==
  LET ok == allowed /\ Visible(r)
  IN /\ rp' = IF ok THEN [rp EXCEPT ![r] = Empty] ELSE rp
     /\ shown' = None /\ UNCHANGED <<src,dst,vault,taken,clock>> /\ Done("deletePoint",r,allowed,ok)

DeleteVault(r,allowed) ==
  LET ok == allowed /\ vault[r] /\ ~Visible(r)
  IN /\ vault' = IF ok THEN [vault EXCEPT ![r] = FALSE] ELSE vault
     /\ rp' = IF ok THEN Purged(r) ELSE rp
     /\ shown' = None /\ UNCHANGED <<src,dst,taken,clock>> /\ Done("deleteVault",r,allowed,ok)

CreateVault(r) == /\ ~vault[r] /\ vault' = [vault EXCEPT ![r] = TRUE]
                  /\ shown' = None /\ UNCHANGED <<src,dst,rp,taken,clock>> /\ Done("createVault",r,TRUE,TRUE)

Read(r) == /\ shown' = IF Visible(r) THEN rp[r].data ELSE None
           /\ UNCHANGED <<src,dst,rp,vault,taken,clock>> /\ Done("read",r,TRUE,TRUE)

Tick == /\ clock < MaxClock /\ clock' = clock + 1
        /\ shown' = None /\ UNCHANGED <<src,dst,rp,vault,taken>> /\ Done("tick","r1",TRUE,TRUE)

Next == \/ \E r \in Regions, v \in Values : Write(r,v)
        \/ \E r \in Regions, ttl \in {1,Never}, a \in BOOLEAN : Backup(r,ttl,a)
        \/ \E r \in Regions, a \in BOOLEAN : Restore(r,a) \/ DeletePoint(r,a) \/ DeleteVault(r,a)
        \/ \E r \in Regions : CreateVault(r) \/ Read(r)
        \/ Tick

TypeOK == /\ clock \in 0..MaxClock /\ src \in [Regions -> Values] /\ dst \in [Regions -> Values \cup {None}]
          /\ vault \in [Regions -> BOOLEAN] /\ shown \in Values \cup {None}
\* A recovery point holds the table as it was when it was backed up.
SnapshotCopy == \A r \in Regions : rp[r].live => rp[r].data = taken[r]
\* A completed restore writes the recovery point's copy, not the live table.
RestoreFromCopy == (last.kind = "restore" /\ last.ok) => dst[last.region] = taken[last.region]
\* A restore that does not complete leaves every table as it was.
FailedRestoreFrame == (last.kind = "restore" /\ ~last.ok) => ~last.tables
\* Deleting a recovery point never touches a source or restored table.
DeleteKeepsTables == last.kind = "deletePoint" => ~last.tables
\* A read at or after DeleteAt reports nothing.
RetentionOnRead == (last.kind = "read" /\ shown # None) => (rp[last.region].del = Never \/ clock < rp[last.region].del)
\* A deleted vault holds no retained recovery point.
VaultGuard == \A r \in Regions : ~vault[r] => ~Visible(r)
\* A denied request changes nothing.
DeniedFrame == ~last.allowed => ~last.any
\* A refused backup or deletion changes nothing.
RefusedFrame == (last.kind \in {"backup","deletePoint","deleteVault"} /\ ~last.ok) => ~last.any
\* An operation in one Region leaves the other Region as it was.
RegionFrame == ~last.other
=============================================================================
