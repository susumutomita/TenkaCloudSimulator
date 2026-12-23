--------------------------- MODULE MediaPackageOrigins ---------------------------
\* Bounded model of AWS Elemental MediaPackage origin endpoints under live
\* channels and MediaPackage VOD packaging configurations under packaging
\* groups (internal/aws/catalog/mediapackage_endpoints.go): two Regions, one
\* channel and one group ID, two endpoint and two configuration IDs, quotas of
\* EndpointMax per channel and ConfigMax per group, an optional DRM
\* (Encryption) request and an allow or deny decision on every request.
\* "changed" is computed from the state before and after the step.
EXTENDS Naturals, FiniteSets
CONSTANTS EndpointMax, ConfigMax
VARIABLES channels, endpoints, groups, configs, last
vars == <<channels, endpoints, groups, configs, last>>
Regions == {"east", "tokyo"}
Channels == {"c1"}
Groups == {"g1"}
EndpointIds == {"e1", "e2"}
ConfigIds == {"k1", "k2"}
Ops == {"none", "createChannel", "deleteChannel", "createEndpoint", "deleteEndpoint",
        "createGroup", "deleteGroup", "createConfig", "deleteConfig"}

state == <<channels, endpoints, groups, configs>>
Part(r) == <<channels[r], endpoints[r], groups[r], configs[r]>>
EndpointsOf(r, c) == {e \in endpoints[r] : e[2] = c}
ConfigsOf(r, g) == {k \in configs[r] : k[2] = g}
Used(set, id) == \E x \in set : x[1] = id

Init == /\ channels = [r \in Regions |-> {}]
        /\ endpoints = [r \in Regions |-> {}]
        /\ groups = [r \in Regions |-> {}]
        /\ configs = [r \in Regions |-> {}]
        /\ last = [op |-> "none", allowed |-> TRUE, changed |-> FALSE, other |-> FALSE]

Record(op, r, allowed) ==
  last' = [op |-> op, allowed |-> allowed,
           changed |-> (<<channels', endpoints', groups', configs'>> # state),
           other |-> \E o \in Regions \ {r} : <<channels'[o], endpoints'[o], groups'[o], configs'[o]>> # Part(o)]

CreateChannel(r, c, a) ==
  /\ IF a THEN channels' = [channels EXCEPT ![r] = @ \cup {c}] ELSE channels' = channels
  /\ UNCHANGED <<endpoints, groups, configs>>
  /\ Record("createChannel", r, a)

\* A channel with origin endpoints cannot be deleted.
DeleteChannel(r, c, a) ==
  /\ IF a /\ EndpointsOf(r, c) = {} THEN channels' = [channels EXCEPT ![r] = @ \ {c}] ELSE channels' = channels
  /\ UNCHANGED <<endpoints, groups, configs>>
  /\ Record("deleteChannel", r, a)

\* The channel must exist, the ID must be free, the quota must allow it and
\* an Encryption (DRM) request is refused.
CreateEndpoint(r, e, c, drm, a) ==
  /\ IF a /\ ~drm /\ c \in channels[r] /\ ~Used(endpoints[r], e) /\ Cardinality(EndpointsOf(r, c)) < EndpointMax
     THEN endpoints' = [endpoints EXCEPT ![r] = @ \cup {<<e, c, drm>>}]
     ELSE endpoints' = endpoints
  /\ UNCHANGED <<channels, groups, configs>>
  /\ Record("createEndpoint", r, a)

DeleteEndpoint(r, e, a) ==
  /\ IF a THEN endpoints' = [endpoints EXCEPT ![r] = {x \in @ : x[1] # e}] ELSE endpoints' = endpoints
  /\ UNCHANGED <<channels, groups, configs>>
  /\ Record("deleteEndpoint", r, a)

CreateGroup(r, g, a) ==
  /\ IF a THEN groups' = [groups EXCEPT ![r] = @ \cup {g}] ELSE groups' = groups
  /\ UNCHANGED <<channels, endpoints, configs>>
  /\ Record("createGroup", r, a)

\* A packaging group with packaging configurations cannot be deleted.
DeleteGroup(r, g, a) ==
  /\ IF a /\ ConfigsOf(r, g) = {} THEN groups' = [groups EXCEPT ![r] = @ \ {g}] ELSE groups' = groups
  /\ UNCHANGED <<channels, endpoints, configs>>
  /\ Record("deleteGroup", r, a)

CreateConfig(r, k, g, drm, a) ==
  /\ IF a /\ ~drm /\ g \in groups[r] /\ ~Used(configs[r], k) /\ Cardinality(ConfigsOf(r, g)) < ConfigMax
     THEN configs' = [configs EXCEPT ![r] = @ \cup {<<k, g, drm>>}]
     ELSE configs' = configs
  /\ UNCHANGED <<channels, endpoints, groups>>
  /\ Record("createConfig", r, a)

DeleteConfig(r, k, a) ==
  /\ IF a THEN configs' = [configs EXCEPT ![r] = {x \in @ : x[1] # k}] ELSE configs' = configs
  /\ UNCHANGED <<channels, endpoints, groups>>
  /\ Record("deleteConfig", r, a)

Next == \E r \in Regions, c \in Channels, g \in Groups, e \in EndpointIds, k \in ConfigIds, drm \in BOOLEAN, a \in BOOLEAN :
          \/ CreateChannel(r, c, a) \/ DeleteChannel(r, c, a)
          \/ CreateEndpoint(r, e, c, drm, a) \/ DeleteEndpoint(r, e, a)
          \/ CreateGroup(r, g, a) \/ DeleteGroup(r, g, a)
          \/ CreateConfig(r, k, g, drm, a) \/ DeleteConfig(r, k, a)

TypeOK == /\ \A r \in Regions : channels[r] \subseteq Channels /\ groups[r] \subseteq Groups
                                /\ endpoints[r] \subseteq EndpointIds \X Channels \X BOOLEAN
                                /\ configs[r] \subseteq ConfigIds \X Groups \X BOOLEAN
          /\ last.op \in Ops
NoOrphanEndpoints == \A r \in Regions : \A x \in endpoints[r] : x[2] \in channels[r]
NoOrphanConfigurations == \A r \in Regions : \A x \in configs[r] : x[2] \in groups[r]
EndpointQuota == \A r \in Regions, c \in Channels : Cardinality(EndpointsOf(r, c)) <= EndpointMax
ConfigQuota == \A r \in Regions, g \in Groups : Cardinality(ConfigsOf(r, g)) <= ConfigMax
NoDRMStored == \A r \in Regions : (\A x \in endpoints[r] : ~x[3]) /\ (\A x \in configs[r] : ~x[3])
DeniedChangesNothing == ~last.allowed => ~last.changed
RegionIsolation == ~last.other
=============================================================================
