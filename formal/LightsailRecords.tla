------------------------------ MODULE LightsailRecords ------------------------------
EXTENDS Naturals, FiniteSets
VARIABLES disk, ip, op, refusedChange, otherRegion, otherKind
vars == <<disk,ip,op,refusedChange,otherRegion,otherKind>>
Regions == {"east","west"}
Names == {"a","b","c"}
Addrs == {1,2,3,4}
DiskLimit == 2
StaticLimit == 2
Init == /\ disk=[r \in Regions |-> {}] /\ ip=[r \in Regions |-> [n \in Names |-> 0]]
        /\ op="none" /\ refusedChange=FALSE /\ otherRegion=FALSE /\ otherKind=FALSE

Used(r,n) == n \in disk[r] \/ ip[r][n] # 0
IpCount(r) == Cardinality({n \in Names : ip[r][n] # 0})
InUse(a) == \E r \in Regions, n \in Names : ip[r][n] = a
Lowest(a) == a \in Addrs /\ ~InUse(a) /\ \A b \in Addrs : b < a => InUse(b)

Finish(o, r, valid, nd, ni, diskOp) ==
  /\ op' = o
  /\ refusedChange' = (~valid /\ (disk' # disk \/ ip' # ip))
  /\ otherRegion' = \E q \in Regions \ {r} : disk'[q] # disk[q] \/ ip'[q] # ip[q]
  /\ otherKind' = IF diskOp THEN ip' # ip ELSE disk' # disk

CreateDisk(r,n) ==
  LET valid == ~Used(r,n) /\ Cardinality(disk[r]) < DiskLimit
      nd == [disk EXCEPT ![r] = @ \cup {n}]
  IN /\ disk' = IF valid THEN nd ELSE disk
     /\ ip' = ip
     /\ Finish("createDisk", r, valid, nd, ip, TRUE)

Allocate(r,n,a) ==
  LET valid == ~Used(r,n) /\ IpCount(r) < StaticLimit /\ Lowest(a)
      ni == [ip EXCEPT ![r][n] = a]
  IN /\ ip' = IF valid THEN ni ELSE ip
     /\ disk' = disk
     /\ Finish("allocate", r, valid, disk, ni, FALSE)

DeleteDisk(r,n) ==
  LET valid == n \in disk[r]
      nd == [disk EXCEPT ![r] = @ \ {n}]
  IN /\ disk' = IF valid THEN nd ELSE disk
     /\ ip' = ip
     /\ Finish("deleteDisk", r, valid, nd, ip, TRUE)

Release(r,n) ==
  LET valid == ip[r][n] # 0
      ni == [ip EXCEPT ![r][n] = 0]
  IN /\ ip' = IF valid THEN ni ELSE ip
     /\ disk' = disk
     /\ Finish("release", r, valid, disk, ni, FALSE)

Next == (\E r \in Regions, n \in Names : CreateDisk(r,n) \/ DeleteDisk(r,n) \/ Release(r,n))
        \/ (\E r \in Regions, n \in Names, a \in Addrs : Allocate(r,n,a))
        \/ UNCHANGED vars
TypeOK == /\ disk \in [Regions -> SUBSET Names]
          /\ ip \in [Regions -> [Names -> Addrs \cup {0}]]
RefusedFrame == ~refusedChange
NameExclusive == \A r \in Regions, n \in Names : ~(n \in disk[r] /\ ip[r][n] # 0)
DiskLimitHolds == \A r \in Regions : Cardinality(disk[r]) <= DiskLimit
StaticLimitHolds == \A r \in Regions : IpCount(r) <= StaticLimit
AddressUnique == \A r,q \in Regions, n,m \in Names : (ip[r][n] # 0 /\ ip[r][n] = ip[q][m]) => (r = q /\ n = m)
RegionFrame == ~otherRegion
KindFrame == ~otherKind
==============================================================================
