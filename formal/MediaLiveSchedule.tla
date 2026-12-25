---- MODULE MediaLiveSchedule ----
\* Finite model of the simulator's AWS Elemental MediaLive pull inputs,
\* channel input attachments and channel schedules: authorization before
\* mutation, atomic refusals, one channel per input, class pairing, inputs of
\* the request's Region only, follow chains, input switch targets, the action
\* limit and the schedule removed with its channel. A channel that runs is
\* outside this model: every channel here is IDLE. It
\* abstracts the HTTP wire, SQLite, settings and the console.
EXTENDS FiniteSets, Naturals

Home == {"i1"}            \* the input of the request Region
Foreign == {"i3"}         \* an input of another Region
Inputs == Home \cup Foreign
Channels == {"c1", "c2"}
Acts == {"a", "b", "p"}   \* a switches to the attachment of i1; b follows a; p pauses
MaxActs == 2
Classes == {"none", "single", "std"}
Ops == {"init", "createInput", "updateInput", "deleteInput", "createChannel", "updateChannel", "deleteChannel", "addAction", "deleteActions"}

VARIABLES inp, ch, att, sched, before, last
state == [inp |-> inp, ch |-> ch, att |-> att, sched |-> sched]
vars == <<inp, ch, att, sched, before, last>>

\* Every request is authorized before any state is read or written.
Gate(allow, cond) == allow /\ cond

Attachable(c, cls, S) ==
    \A i \in S : i \in Home /\ inp[i] # "none" /\ (cls = "std" => inp[i] = "std")
        /\ \A d \in Channels \ {c} : i \notin att[d]

Apply(op, allow, ok, new) ==
    /\ before' = state
    /\ last' = [op |-> op, allow |-> allow, ok |-> ok]
    /\ IF ok THEN /\ inp' = new.inp /\ ch' = new.ch /\ att' = new.att /\ sched' = new.sched
             ELSE UNCHANGED <<inp, ch, att, sched>>

Init ==
    /\ inp = [i \in Inputs |-> "none"]
    /\ ch = [c \in Channels |-> "none"]
    /\ att = [c \in Channels |-> {}]
    /\ sched = [c \in Channels |-> {}]
    /\ before = state
    /\ last = [op |-> "init", allow |-> TRUE, ok |-> TRUE]

CreateInput(i, cls, allow) ==
    Apply("createInput", allow, Gate(allow, inp[i] = "none"), [state EXCEPT !.inp[i] = cls])

\* An input attached to a STANDARD channel cannot become single-pipeline.
UpdateInput(i, cls, allow) ==
    Apply("updateInput", allow,
          Gate(allow, inp[i] # "none" /\ (cls = "single" => \A c \in Channels : ch[c] = "std" => i \notin att[c])),
          [state EXCEPT !.inp[i] = cls])

\* DeleteInput looks the input up in the request Region only.
DeleteInput(i, allow) ==
    Apply("deleteInput", allow, Gate(allow, i \in Home /\ inp[i] # "none" /\ \A c \in Channels : i \notin att[c]),
          [state EXCEPT !.inp[i] = "none"])

\* Another Region's own requests create and delete its inputs.
ForeignInput(i, cls) ==
    Apply("createInput", TRUE, TRUE, [state EXCEPT !.inp[i] = cls])

CreateChannel(c, cls, S, allow) ==
    Apply("createChannel", allow, Gate(allow, ch[c] = "none" /\ Attachable(c, cls, S)),
          [state EXCEPT !.ch[c] = cls, !.att[c] = S])

\* An attachment that an input switch action names cannot be removed.
UpdateChannel(c, S, allow) ==
    Apply("updateChannel", allow,
          Gate(allow, ch[c] # "none" /\ Attachable(c, ch[c], S) /\ ("a" \in sched[c] => "i1" \in S)),
          [state EXCEPT !.att[c] = S])

DeleteChannel(c, allow) ==
    Apply("deleteChannel", allow, Gate(allow, ch[c] # "none"),
          [state EXCEPT !.ch[c] = "none", !.att[c] = {}, !.sched[c] = {}])

AddAction(c, x, allow) ==
    Apply("addAction", allow,
          Gate(allow, ch[c] # "none" /\ x \notin sched[c] /\ (x = "b" => "a" \in sched[c]) /\ (x = "a" => "i1" \in att[c])
                      /\ Cardinality(sched[c]) < MaxActs),
          [state EXCEPT !.sched[c] = sched[c] \cup {x}])

\* A follow chain is deleted whole.
DeleteActions(c, X, allow) ==
    Apply("deleteActions", allow,
          Gate(allow, ch[c] # "none" /\ X # {} /\ X \subseteq sched[c] /\ ("a" \in X => "b" \notin sched[c] \ X)),
          [state EXCEPT !.sched[c] = sched[c] \ X])

Next ==
    \E allow \in BOOLEAN :
        \/ \E i \in Home, cls \in {"single", "std"} : CreateInput(i, cls, allow)
        \/ \E i \in Home : UpdateInput(i, "single", allow)
        \/ \E i \in Inputs : DeleteInput(i, allow)
        \/ \E i \in Foreign, cls \in {"none", "std"} : ForeignInput(i, cls)
        \/ \E c \in Channels, cls \in {"single", "std"}, S \in SUBSET Inputs : CreateChannel(c, cls, S, allow)
        \/ \E c \in Channels, S \in SUBSET Home : UpdateChannel(c, S, allow)
        \/ \E c \in Channels : DeleteChannel(c, allow)
        \/ \E c \in Channels, x \in Acts : AddAction(c, x, allow)
        \/ \E c \in Channels, X \in SUBSET Acts : DeleteActions(c, X, allow)

TypeOK ==
    /\ inp \in [Inputs -> Classes]
    /\ ch \in [Channels -> Classes]
    /\ att \in [Channels -> SUBSET Inputs]
    /\ sched \in [Channels -> SUBSET Acts]
    /\ last \in [op: Ops, allow: BOOLEAN, ok: BOOLEAN]

\* A denied request never succeeds.
AuthorizationGate == last.ok => last.allow
\* A refused request changes nothing.
RefusalFrame == ~last.ok => state = before
\* An input is attached to at most one channel.
SingleAttachment == \A i \in Inputs : \A c \in Channels : \A d \in Channels : c # d => ~(i \in att[c] /\ i \in att[d])
\* Every attached input exists in the request Region.
AttachmentsLocal == \A c \in Channels : \A i \in att[c] : i \in Home /\ inp[i] # "none"
\* A STANDARD channel attaches only STANDARD inputs.
ClassPairing == \A c \in Channels : \A i \in att[c] : ch[c] = "std" => inp[i] = "std"
\* A follow action never outlives the action it follows.
FollowClosed == \A c \in Channels : "b" \in sched[c] => "a" \in sched[c]
\* An input switch action names an attachment of its channel.
SwitchTargetsAttached == \A c \in Channels : "a" \in sched[c] => "i1" \in att[c]
\* No schedule or attachment outlives its channel.
ScheduleWithChannel == \A c \in Channels : ch[c] = "none" => sched[c] = {} /\ att[c] = {}
\* A schedule holds at most its limit of actions.
ActionBound == \A c \in Channels : Cardinality(sched[c]) <= MaxActs
\* A request in this Region never changes another Region's input.
PeerFrame == last.op \in {"deleteInput", "createChannel", "updateChannel", "deleteChannel", "addAction", "deleteActions"} =>
    \A i \in Foreign : inp[i] = before.inp[i]
====
