----------------------- MODULE IoTWirelessUplinkRouting -----------------------
\* Two LoRaWAN devices and two destinations in one Region, plus a device of a
\* peer Region. A device names a live destination; TestWirelessDevice routes
\* the Hello uplink to the destination the device names and keeps one uplink
\* per device. Each request carries an IAM decision and a validity outcome.
EXTENDS Naturals
CONSTANTS Devices, Dests
VARIABLES live, binding, dests, uplink, peerUplink, peerTested, op, ok, dec, last, prior
vars == <<live, binding, dests, uplink, peerUplink, peerTested, op, ok, dec, last, prior>>
None == "none"
state == <<live, binding, dests, uplink>>
Decisions == {"allow", "deny", "implicit"}

Init == /\ live = {} /\ binding = [d \in Devices |-> None] /\ dests = Dests
        /\ uplink = [d \in Devices |-> None] /\ peerUplink = None /\ peerTested = None
        /\ op = "init" /\ ok = TRUE /\ dec = "allow" /\ last = None
        /\ prior = <<{}, [d \in Devices |-> None], Dests, [d \in Devices |-> None]>>

\* A request is applied only when IAM allows it and its input is valid.
Step(name, d, decision, valid, change) ==
  /\ op' = name /\ last' = d /\ dec' = decision /\ prior' = state
  /\ ok' = (decision = "allow" /\ valid)
  /\ IF decision = "allow" /\ valid THEN change ELSE UNCHANGED <<live, binding, dests, uplink>>
  /\ UNCHANGED <<peerUplink, peerTested>>

CreateDevice(d, t, x) ==
  Step("create", d, x, d \notin live /\ t \in dests,
       /\ live' = live \cup {d} /\ binding' = [binding EXCEPT ![d] = t] /\ UNCHANGED <<dests, uplink>>)

UpdateDevice(d, t, x) ==
  Step("update", d, x, d \in live /\ t \in dests,
       /\ binding' = [binding EXCEPT ![d] = t] /\ UNCHANGED <<live, dests, uplink>>)

DeleteDestination(t, x) ==
  Step("deleteDestination", None, x, t \in dests /\ \A d \in live : binding[d] # t,
       /\ dests' = dests \ {t} /\ UNCHANGED <<live, binding, uplink>>)

CreateDestination(t, x) ==
  Step("createDestination", None, x, t \notin dests,
       /\ dests' = dests \cup {t} /\ UNCHANGED <<live, binding, uplink>>)

TestDevice(d, x) ==
  Step("test", d, x, d \in live /\ binding[d] \in dests,
       /\ uplink' = [uplink EXCEPT ![d] = binding[d]] /\ UNCHANGED <<live, binding, dests>>)

DeleteDevice(d, x) ==
  Step("deleteDevice", d, x, d \in live,
       /\ live' = live \ {d} /\ binding' = [binding EXCEPT ![d] = None]
       /\ uplink' = [uplink EXCEPT ![d] = None] /\ UNCHANGED dests)

\* A test in the peer Region touches only that Region's uplink.
TestPeer(t) ==
  /\ peerUplink' = t /\ peerTested' = t
  /\ op' = "peer" /\ ok' = TRUE /\ dec' = "allow" /\ last' = None /\ prior' = state
  /\ UNCHANGED <<live, binding, dests, uplink>>

Next == \/ \E d \in Devices, t \in Dests, x \in Decisions :
             CreateDevice(d, t, x) \/ UpdateDevice(d, t, x) \/ TestDevice(d, x) \/ DeleteDevice(d, x)
        \/ \E t \in Dests, x \in Decisions : DeleteDestination(t, x) \/ CreateDestination(t, x)
        \/ \E t \in Dests : TestPeer(t)

TypeOK == /\ live \subseteq Devices /\ dests \subseteq Dests
          /\ binding \in [Devices -> Dests \cup {None}] /\ uplink \in [Devices -> Dests \cup {None}]
          /\ ok \in BOOLEAN /\ dec \in Decisions
\* Every live device names a live destination.
LiveReferences == \A d \in live : binding[d] \in dests
\* A stored uplink belongs to a live device.
UplinkOwnedByDevice == \A d \in Devices : uplink[d] # None => d \in live
\* A successful test records exactly the destination the device names.
RoutedToBinding == (op = "test" /\ ok) => uplink = [prior[4] EXCEPT ![last] = binding[last]]
\* A refused request changes nothing.
RefusalFrame == ~ok => state = prior
\* Only a request IAM allowed changes state.
AuthorizedChange == state # prior => dec = "allow"
\* Requests in this Region never change the peer Region's uplink.
PeerIsolation == peerUplink = peerTested
=============================================================================
