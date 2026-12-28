----------------------- MODULE StackIngressRevocation -----------------------
\* One ingress rule of a security group that a stack owns, and connections to the
\* virtual machine of that stack. EC2 revokes the rule once while the machine runs.
\* The lease is the machine's view of the rules; the gate is its lock: a frame takes
\* it shared, a change takes it alone.
EXTENDS FiniteSets
CONSTANT Connections
VARIABLES stored, lease, change, answer, frames, connection, network, unruled
vars == <<stored, lease, change, answer, frames, connection, network, unruled>>

Init == /\ stored = TRUE /\ lease = TRUE /\ change = "none" /\ answer = "none"
        /\ frames = {} /\ connection = [c \in Connections |-> "new"]
        /\ network = TRUE /\ unruled = FALSE
Shared == change \notin {"waiting", "alone", "committed"}
\* A view that differs from the stored rules admits nothing.
Admits == lease = stored /\ lease
\* The groups decide once, before the first frame of a connection.
Open(c) == /\ network /\ Shared /\ connection[c] = "new"
           /\ connection' = [connection EXCEPT ![c] = IF Admits THEN "open" ELSE "refused"]
           /\ unruled' = (unruled \/ (connection'[c] = "open" /\ ~stored))
           /\ UNCHANGED <<stored, lease, change, answer, frames, network>>
Passes(c) == lease = stored
\* A refused frame ends the network of the machine.
Frame(c) == /\ network /\ Shared /\ connection[c] = "open" /\ c \notin frames
            /\ IF Passes(c) THEN frames' = frames \cup {c} /\ UNCHANGED network
                            ELSE network' = FALSE /\ UNCHANGED frames
            /\ UNCHANGED <<stored, lease, change, answer, connection, unruled>>
FrameEnds(c) == /\ c \in frames /\ frames' = frames \ {c}
                /\ UNCHANGED <<stored, lease, change, answer, connection, network, unruled>>
Close(c) == /\ connection[c] = "open" /\ c \notin frames
            /\ connection' = [connection EXCEPT ![c] = "closed"]
            /\ UNCHANGED <<stored, lease, change, answer, frames, network, unruled>>

Request == /\ change = "none" /\ change' = "waiting"
           /\ UNCHANGED <<stored, lease, answer, frames, connection, network, unruled>>
\* A frame that the machine does not take can hold the gate for long.
GiveUp == /\ change = "waiting" /\ frames # {}
          /\ change' = "done" /\ answer' = "failed"
          /\ UNCHANGED <<stored, lease, frames, connection, network, unruled>>
Enter == /\ change = "waiting" /\ frames = {} /\ change' = "alone"
         /\ UNCHANGED <<stored, lease, answer, frames, connection, network, unruled>>
\* A dry run, or a request that also names a rule that is not there.
Refuse == /\ change = "alone" /\ change' = "done" /\ answer' = "failed"
          /\ UNCHANGED <<stored, lease, frames, connection, network, unruled>>
Commit == /\ change = "alone" /\ change' = "committed" /\ stored' = FALSE
          /\ UNCHANGED <<lease, answer, frames, connection, network, unruled>>
Follow == /\ change = "committed" /\ lease' = stored
          /\ change' = "done" /\ answer' = "revoked"
          /\ UNCHANGED <<stored, frames, connection, network, unruled>>
\* SQLite reported an error, and the change may be there or not.
CommitUnknown == /\ change = "alone" /\ stored' \in BOOLEAN
                 /\ change' = "done" /\ answer' = "unknown"
                 /\ UNCHANGED <<lease, frames, connection, network, unruled>>
Next == \/ Request \/ GiveUp \/ Enter \/ Refuse \/ Commit \/ Follow \/ CommitUnknown
        \/ \E c \in Connections: Open(c) \/ Frame(c) \/ FrameEnds(c) \/ Close(c)
Spec == Init /\ [][Next]_vars

TypeOK == /\ stored \in BOOLEAN /\ lease \in BOOLEAN /\ network \in BOOLEAN /\ unruled \in BOOLEAN
          /\ change \in {"none", "waiting", "alone", "committed", "done"}
          /\ answer \in {"none", "failed", "revoked", "unknown"}
          /\ frames \subseteq Connections
          /\ connection \in [Connections -> {"new", "open", "refused", "closed"}]
ConnectionNeedsRule == ~unruled
RevokedRuleIsGone == answer = "revoked" => ~stored /\ ~lease
FailedChangesNothing == answer = "failed" => stored /\ lease
ChangeIsAlone == change \in {"alone", "committed"} => frames = {}
\* Also an open connection whose rule is gone does not cost the machine its network.
NetworkSurvives == answer # "unknown" => network
=============================================================================
