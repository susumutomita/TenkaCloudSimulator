---------------------------- MODULE MGNInventory ----------------------------
(* AWS Transform MGN source servers that come from inventory imports.
   Two server slots, two applications, two user-provided IDs and a quota of
   one server per application. An import row is refused when the caller may
   not read the object or when any of its steps fails, and then changes
   nothing; without a disk report servers never replicate, so they stay
   PENDING_INSTALLATION until they are disconnected, archived or deleted. This
   is a bounded model, not a proof of the implementation. *)
EXTENDS FiniteSets, Naturals

Servers == {"s1", "s2"}
Apps == {"a1", "a2"}
Names == {"n1", "n2"}
None == "none"
Quota == 1
States == {"PENDING_INSTALLATION", "DISCONNECTED"}
Launchable == {"READY_FOR_TEST", "TESTING", "READY_FOR_CUTOVER", "CUTTING_OVER", "CUTOVER"}

VARIABLES servers, apps, state, archived, app, name, refused, before

data == <<servers, apps, state, archived, app, name>>
vars == <<servers, apps, state, archived, app, name, refused, before>>

Members(a) == {s \in servers : app[s] = a}

Init ==
  /\ servers = {} /\ apps = {}
  /\ state = [s \in Servers |-> "PENDING_INSTALLATION"]
  /\ archived = [s \in Servers |-> FALSE]
  /\ app = [s \in Servers |-> None]
  /\ name = [s \in Servers |-> None]
  /\ refused = FALSE
  /\ before = <<{}, {}, [s \in Servers |-> "PENDING_INSTALLATION"], [s \in Servers |-> FALSE], [s \in Servers |-> None], [s \in Servers |-> None]>>

\* A refused request records the state it left untouched.
Refuse == /\ refused' = TRUE /\ before' = data /\ UNCHANGED data
Accept == /\ refused' = FALSE /\ before' = before

\* One import row: the server named n (found by its user-provided ID or
\* created in slot s) joins application a, which is created when missing.
\* allow is the s3:GetObject decision; a denied read or a failing step
\* refuses the whole row.
ImportRow(s, n, a, allow) ==
  LET existing == {x \in servers : name[x] = n}
      target == IF existing # {} THEN CHOOSE x \in existing : TRUE ELSE s
      creates == existing = {}
      ok == /\ allow
            /\ creates => s \notin servers
            /\ ~archived[target]
            /\ app[target] \in {None, a}
            /\ app[target] = a \/ Cardinality(Members(a)) < Quota
  IN IF ok
     THEN /\ servers' = servers \cup {target}
          /\ apps' = apps \cup {a}
          /\ name' = [name EXCEPT ![target] = n]
          /\ state' = IF creates THEN [state EXCEPT ![target] = "PENDING_INSTALLATION"] ELSE state
          /\ archived' = IF creates THEN [archived EXCEPT ![target] = FALSE] ELSE archived
          /\ app' = [app EXCEPT ![target] = a]
          /\ Accept
     ELSE Refuse

Associate(a, s) ==
  IF a \in apps /\ s \in servers /\ app[s] = None /\ Cardinality(Members(a)) < Quota
  THEN /\ app' = [app EXCEPT ![s] = a] /\ UNCHANGED <<servers, apps, state, archived, name>> /\ Accept
  ELSE Refuse

Disassociate(a, s) ==
  IF s \in servers /\ app[s] = a
  THEN /\ app' = [app EXCEPT ![s] = None] /\ UNCHANGED <<servers, apps, state, archived, name>> /\ Accept
  ELSE Refuse

Disconnect(s) ==
  IF s \in servers /\ ~archived[s] /\ state[s] # "DISCONNECTED"
  THEN /\ state' = [state EXCEPT ![s] = "DISCONNECTED"] /\ UNCHANGED <<servers, apps, archived, app, name>> /\ Accept
  ELSE Refuse

Archive(s) ==
  IF s \in servers /\ ~archived[s] /\ state[s] = "DISCONNECTED"
  THEN /\ archived' = [archived EXCEPT ![s] = TRUE] /\ UNCHANGED <<servers, apps, state, app, name>> /\ Accept
  ELSE Refuse

\* ChangeServerLifeCycleState: without a disk report of the team operator, which
\* this model leaves out, no server is launchable.
ChangeLifeCycle(s) == Refuse

DeleteServer(s) ==
  IF s \in servers
  THEN /\ servers' = servers \ {s}
       /\ app' = [app EXCEPT ![s] = None]
       /\ name' = [name EXCEPT ![s] = None]
       /\ archived' = [archived EXCEPT ![s] = FALSE]
       /\ state' = [state EXCEPT ![s] = "PENDING_INSTALLATION"]
       /\ UNCHANGED apps /\ Accept
  ELSE Refuse

DeleteApp(a) ==
  IF a \in apps /\ Members(a) = {}
  THEN /\ apps' = apps \ {a} /\ UNCHANGED <<servers, state, archived, app, name>> /\ Accept
  ELSE Refuse

Next ==
  \/ \E s \in Servers, n \in Names, a \in Apps, allow \in BOOLEAN : ImportRow(s, n, a, allow)
  \/ \E a \in Apps, s \in Servers : Associate(a, s) \/ Disassociate(a, s)
  \/ \E s \in Servers : Disconnect(s) \/ Archive(s) \/ ChangeLifeCycle(s) \/ DeleteServer(s)
  \/ \E a \in Apps : DeleteApp(a)

TypeOK ==
  /\ servers \subseteq Servers /\ apps \subseteq Apps
  /\ state \in [Servers -> States \cup Launchable]
  /\ archived \in [Servers -> BOOLEAN]
  /\ app \in [Servers -> Apps \cup {None}]
  /\ name \in [Servers -> Names \cup {None}]
  /\ refused \in BOOLEAN

\* A server belongs only to an application that exists.
MembershipLive == \A s \in servers : app[s] # None => app[s] \in apps

\* Max source servers per application.
ApplicationQuota == \A a \in Apps : Cardinality(Members(a)) <= Quota

\* MarkAsArchived accepts only DISCONNECTED (or CUTOVER, never reached) servers.
ArchivedDisconnected == \A s \in servers : archived[s] => state[s] = "DISCONNECTED"

\* Without a disk report no server becomes launchable.
NeverLaunchable == \A s \in Servers : state[s] \notin Launchable

\* The user-provided ID identifies at most one server.
UniqueNames == \A x, y \in servers : x # y => name[x] # name[y]

\* Every stored server was named by its import row.
ServersNamed == \A s \in servers : name[s] \in Names

\* A refused request or row changes nothing.
RefusedFrame == refused => data = before

Spec == Init /\ [][Next]_vars
=============================================================================
