---------------------- MODULE GameLiftStreamsAssociations ----------------------
\* Bounded model of Amazon GameLift Streams stream groups and application
\* associations in internal/aws/catalog/gameliftstreams.go: three
\* applications (two READY, one ERROR), one stream group slot whose age is
\* young (< 180 days), old (180-365 days) or expired, a primary and a remote
\* location, and a peer Region that no action may touch.
EXTENDS Naturals, FiniteSets
VARIABLES apps, group, assoc, links, default, locs, age, last, permit, late, prior, peer
state == <<apps, group, assoc, links, default, locs>>
vars == <<apps, group, assoc, links, default, locs, age, last, permit, late, prior, peer>>
Apps == {"a1", "a2", "a3"}
Ready == {"a1", "a2"}
Primary == "home"
Locations == {"home", "remote"}
Ages == {"young", "old", "expired"}
None == "none"
Results == {"none", "changed", "refused", "deleted"}
Pick(s) == CHOOSE a \in s : TRUE

Init == /\ apps = Apps /\ group = FALSE /\ assoc = {} /\ links = {} /\ default = None
        /\ locs = {} /\ age = "young" /\ last = "none" /\ permit = TRUE /\ late = FALSE
        /\ prior = <<Apps, FALSE, {}, {}, None, {}>> /\ peer = 0

Refuse == /\ last' = "refused" /\ UNCHANGED state

\* CreateStreamGroup: CreateStreamGroup and, with a default application,
\* AssociateApplications on the application and the new group are
\* authorized first; the default must be READY. The primary location is
\* always added.
Create(d, allowCreate, allowAssociate) ==
  LET authorized == allowCreate /\ (d = None \/ allowAssociate)
      admitted == authorized /\ ~group /\ (d = None \/ (d \in apps /\ d \in Ready))
  IN /\ permit' = (allowCreate /\ (d = None \/ allowAssociate)) /\ prior' = state
     /\ IF ~admitted THEN Refuse /\ UNCHANGED late
        ELSE /\ group' = TRUE /\ locs' = {Primary} /\ age' = "young" /\ last' = "changed"
             /\ assoc' = (IF d = None THEN {} ELSE {d}) /\ links' = assoc' /\ default' = d
             /\ late' = late /\ UNCHANGED apps
     /\ UNCHANGED peer /\ (~admitted => UNCHANGED age)

\* AssociateApplications: the group and every application are authorized;
\* the group is ACTIVE and younger than 180 days; every application is READY.
\* The first application becomes the default of a group without one.
Associate(s, allowGroup, allowApps) ==
  LET admitted == allowGroup /\ allowApps /\ group /\ age = "young" /\ s \subseteq apps /\ s \subseteq Ready
  IN /\ s # {} /\ permit' = (allowGroup /\ allowApps) /\ prior' = state
     /\ IF ~admitted THEN Refuse /\ UNCHANGED late
        ELSE /\ assoc' = assoc \cup s /\ links' = links \cup s
             /\ default' = (IF default = None THEN Pick(s) ELSE default)
             /\ last' = "changed" /\ UNCHANGED <<apps, group, locs>>
             /\ late' = (late \/ (assoc' \ assoc # {} /\ age # "young"))
     /\ UNCHANGED <<age, peer>>

\* DisassociateApplications: the group is ACTIVE; removing the default
\* picks a remaining application, or none.
Disassociate(s, allow) ==
  LET admitted == allow /\ group /\ age # "expired"
      kept == assoc \ s
  IN /\ s # {} /\ permit' = allow /\ prior' = state
     /\ IF ~admitted THEN Refuse
        ELSE /\ assoc' = kept /\ links' = links \ s
             /\ default' = (IF default \in s THEN (IF kept = {} THEN None ELSE Pick(kept)) ELSE default)
             /\ last' = "changed" /\ UNCHANGED <<apps, group, locs>>
     /\ UNCHANGED <<age, late, peer>>

\* Add or remove a location: the group is ACTIVE; the primary stays.
AddLocation(l) ==
  /\ permit' = TRUE /\ prior' = state
  /\ IF group /\ age # "expired" /\ l \notin locs THEN /\ locs' = locs \cup {l} /\ last' = "changed" /\ UNCHANGED <<apps, group, assoc, links, default>>
     ELSE Refuse
  /\ UNCHANGED <<age, late, peer>>
RemoveLocation(l) ==
  /\ permit' = TRUE /\ prior' = state
  /\ IF group /\ age # "expired" /\ l \in locs /\ l # Primary THEN /\ locs' = locs \ {l} /\ last' = "changed" /\ UNCHANGED <<apps, group, assoc, links, default>>
     ELSE Refuse
  /\ UNCHANGED <<age, late, peer>>

\* DeleteApplication: refused while any stream group links the application.
DeleteApp(a) ==
  /\ a \in apps /\ permit' = TRUE /\ prior' = state
  /\ IF a \in links THEN Refuse
     ELSE /\ apps' = apps \ {a} /\ last' = "deleted" /\ UNCHANGED <<group, assoc, links, default, locs>>
  /\ UNCHANGED <<age, late, peer>>

\* DeleteStreamGroup removes every association that refers to the group.
DeleteGroup(allow) ==
  /\ group /\ permit' = allow /\ prior' = state
  /\ IF ~allow THEN Refuse
     ELSE /\ group' = FALSE /\ assoc' = {} /\ links' = {} /\ default' = None /\ locs' = {} /\ last' = "deleted"
          /\ UNCHANGED apps
  /\ UNCHANGED <<age, late, peer>>

\* The engine clock moves on; the age is evaluated on read.
Tick == /\ group /\ age # "expired"
        /\ age' = (IF age = "young" THEN "old" ELSE "expired")
        /\ last' = "none" /\ permit' = TRUE /\ prior' = state
        /\ UNCHANGED <<apps, group, assoc, links, default, locs, late, peer>>

Next == \/ \E d \in Apps \cup {None}, c, a \in BOOLEAN : Create(d, c, a)
        \/ \E s \in SUBSET Apps, g, a \in BOOLEAN : Associate(s, g, a)
        \/ \E s \in SUBSET Apps, a \in BOOLEAN : Disassociate(s, a)
        \/ \E l \in Locations : AddLocation(l) \/ RemoveLocation(l)
        \/ \E a \in Apps : DeleteApp(a)
        \/ \E a \in BOOLEAN : DeleteGroup(a)
        \/ Tick

TypeOK == /\ apps \subseteq Apps /\ group \in BOOLEAN /\ assoc \subseteq Apps /\ links \subseteq Apps
          /\ default \in Apps \cup {None} /\ locs \subseteq Locations /\ age \in Ages
          /\ last \in Results /\ permit \in BOOLEAN /\ late \in BOOLEAN
BothSides == assoc = links
DefaultAssociated == /\ (default = None) <=> (assoc = {})
                     /\ default # None => default \in assoc
AssociatedExist == assoc \subseteq apps
AssociatedReady == assoc \subseteq Ready
PrimaryKept == group => Primary \in locs
NoGroupNoLinks == ~group => assoc = {}
RefusedFrame == last = "refused" => state = prior
AuthorizedChange == last \in {"changed", "deleted"} => permit
NoLateAssociation == ~late
RegionIsolation == peer = 0
=============================================================================
