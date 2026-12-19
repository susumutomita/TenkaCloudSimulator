--------------------------- MODULE ChimeSDKSessions ---------------------------
(* One Amazon Chime SDK meeting with its attendees and one messaging channel
   with its memberships. Every request is authorized and validated before it
   writes; a refused request leaves the whole state as it was. *)
EXTENDS Naturals, FiniteSets
Users == {"u1", "u2", "u3"}
Mod == "u1"
VARIABLES st, prior, permit
vars == <<st, prior, permit>>
Empty == [live |-> FALSE, att |-> {}, max |-> 1, chan |-> FALSE, mode |-> "UNRESTRICTED",
          members |-> {}, inviter |-> [u \in Users |-> Mod], users |-> Users, mod |-> "none"]
Init == st = Empty /\ prior = Empty /\ permit = TRUE

\* Apply a change only when IAM allows it and the service rules accept it.
Do(allow, rule, next) == /\ prior' = st /\ permit' = (allow /\ rule)
                         /\ st' = IF allow /\ rule THEN next ELSE st

CreateMeeting(m, allow) == Do(allow, ~st.live, [st EXCEPT !.live = TRUE, !.max = m, !.att = {}])
AddAttendee(u, allow) == Do(allow, st.live /\ (u \in st.att \/ Cardinality(st.att) < st.max),
                            [st EXCEPT !.att = st.att \cup {u}])
DeleteAttendee(u, allow) == Do(allow, st.live /\ u \in st.att, [st EXCEPT !.att = st.att \ {u}])
DeleteMeeting(allow) == Do(allow, st.live, [st EXCEPT !.live = FALSE, !.att = {}])

CreateChannel(md, allow) == Do(allow, ~st.chan /\ Mod \in st.users,
                               [st EXCEPT !.chan = TRUE, !.mode = md, !.members = {}, !.mod = Mod])
\* The moderator role belongs to the creator's user row: it is cleared when
\* that user is deleted and not restored when the same ID is created again.
IsMod(b) == st.mod = b
Entitled(b) == IsMod(b) \/ (st.mode = "UNRESTRICTED" /\ b \in st.members)
Join(b, u, allow) == Do(allow, st.chan /\ b \in st.users /\ u \in st.users /\ u \notin st.members /\ Entitled(b),
                        [st EXCEPT !.members = st.members \cup {u}, !.inviter[u] = b])
Leave(b, u, allow) == Do(allow, st.chan /\ u \in st.members /\ (b = u \/ IsMod(b)),
                         [st EXCEPT !.members = st.members \ {u}])
DeleteChannel(b, allow) == Do(allow, st.chan /\ IsMod(b), [st EXCEPT !.chan = FALSE, !.members = {}, !.mod = "none"])
DeleteUser(u, allow) == Do(allow, u \in st.users,
                           [st EXCEPT !.users = st.users \ {u}, !.members = st.members \ {u},
                                      !.mod = IF st.mod = u THEN "none" ELSE st.mod])
CreateUser(u, allow) == Do(allow, u \notin st.users, [st EXCEPT !.users = st.users \cup {u}])

Next == \E allow \in BOOLEAN :
          \/ \E m \in {1, 2} : CreateMeeting(m, allow)
          \/ \E u \in Users : AddAttendee(u, allow) \/ DeleteAttendee(u, allow) \/ DeleteUser(u, allow) \/ CreateUser(u, allow)
          \/ DeleteMeeting(allow)
          \/ \E md \in {"UNRESTRICTED", "RESTRICTED"} : CreateChannel(md, allow)
          \/ \E b, u \in Users : Join(b, u, allow) \/ Leave(b, u, allow)
          \/ \E b \in Users : DeleteChannel(b, allow)

TypeOK == /\ permit \in BOOLEAN /\ st.att \subseteq Users /\ st.members \subseteq Users
          /\ st.max \in {1, 2} /\ st.mode \in {"UNRESTRICTED", "RESTRICTED"}
AttendeeLimit == Cardinality(st.att) <= st.max
NoOrphanAttendees == ~st.live => st.att = {}
NoOrphanMemberships == /\ (~st.chan => st.members = {}) /\ st.members \subseteq st.users
ModeratorIsLive == st.mod # "none" => st.chan /\ st.mod \in st.users
RestrictedInvites == st.mode = "RESTRICTED" => \A u \in st.members : st.inviter[u] = Mod
RefusedRequestFrame == ~permit => st = prior
=============================================================================
