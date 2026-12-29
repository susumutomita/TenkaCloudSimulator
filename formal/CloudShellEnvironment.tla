----------------------- MODULE CloudShellEnvironment -----------------------
\* The one machine of AWS CloudShell of a simulator, and two people with different
\* roles who may open it. A start, a stop and the cleanup of a machine take time.
\* A sign-in ends and a role loses its permission at any moment.
EXTENDS Naturals, FiniteSets

CONSTANT People

VARIABLES state,    \* of the environment
          owner,    \* the person of the environment, or Nobody
          alive,    \* the machines that still have a process or a file
          started,  \* how many machines have started
          traces,   \* whose work is in the machines that are alive
          signed, allowed,
          granted,  \* the people whose sign-in the machine may use
          issued,   \* the people for whom the machine got credentials
          pages,    \* the people who have the terminal on a page
          last      \* the last step, who made it, and whether it was right

vars == <<state, owner, alive, started, traces, signed, allowed, granted, issued, pages, last>>

Nobody == "nobody"
Starts == 3
Up == state \in {"creating", "running"}
May(p) == p \in signed /\ p \in allowed
InUse == pages # {} \/ (state = "creating" /\ granted \cap signed # {})
Step(event, p, right) == last' = [event |-> event, person |-> p, right |-> right]
Quiet == Step("other", Nobody, TRUE)

Init == /\ state = "none" /\ owner = Nobody /\ alive = {} /\ started = 0 /\ traces = {}
        /\ signed = People /\ allowed = People /\ granted = {} /\ issued = {} /\ pages = {}
        /\ last = [event |-> "init", person |-> Nobody, right |-> TRUE]

\* The first request of a person starts a machine. It is a new one each time.
Start(p) == /\ May(p) /\ state = "none" /\ started < Starts
            /\ state' = "creating" /\ owner' = p /\ granted' = {p} /\ started' = started + 1
            /\ alive' = alive \cup {started + 1}
            /\ Step("start", p, alive = {} /\ traces = {} /\ issued = {})
            /\ UNCHANGED <<traces, signed, allowed, issued, pages>>
Join(p) == /\ May(p) /\ Up /\ owner = p
           /\ granted' = granted \cup {p} /\ Quiet
           /\ UNCHANGED <<state, owner, alive, started, traces, signed, allowed, issued, pages>>
Launched == /\ state = "creating" /\ state' = "running" /\ Quiet
            /\ UNCHANGED <<owner, alive, started, traces, signed, allowed, granted, issued, pages>>

\* The end of the machine begins. Its credentials end at once.
Halt == state' = "stopping" /\ granted' = {} /\ issued' = {}
TakeOver(p) == /\ May(p) /\ Up /\ owner # p /\ ~InUse
               /\ Halt /\ Step("takeover", p, pages = {})
               /\ UNCHANGED <<owner, alive, started, traces, signed, allowed, pages>>
StopNow(p) == /\ May(p) /\ Up /\ owner = p
              /\ Halt /\ Step("stop", p, p = owner)
              /\ UNCHANGED <<owner, alive, started, traces, signed, allowed, pages>>
\* Nobody typed for a while, a start failed, or the machine ended by itself.
Fail == /\ Up /\ Halt /\ Quiet
        /\ UNCHANGED <<owner, alive, started, traces, signed, allowed, pages>>
\* A stop that leaves something is tried again. A page has lost its shell.
Clean == /\ state = "stopping"
         /\ alive' = {} /\ traces' = {} /\ pages' = {} /\ state' = "none" /\ owner' = Nobody /\ Quiet
         /\ UNCHANGED <<started, signed, allowed, granted, issued>>

Attach(p) == /\ May(p) /\ state = "running" /\ owner = p
             /\ pages' = pages \cup {p} /\ traces' = traces \cup {p}
             /\ Step("attach", p, p = owner /\ May(p))
             /\ UNCHANGED <<state, owner, alive, started, signed, allowed, granted, issued>>
\* Input, and output that a page shows.
Use(p) == /\ p \in pages /\ state = "running" /\ May(p)
          /\ Step("use", p, p = owner /\ May(p))
          /\ UNCHANGED <<state, owner, alive, started, traces, signed, allowed, granted, issued, pages>>
Leave(p) == /\ p \in pages /\ pages' = pages \ {p} /\ Quiet
            /\ UNCHANGED <<state, owner, alive, started, traces, signed, allowed, granted, issued>>

\* The machine asks its metadata address for credentials.
Issue(p) == /\ Up /\ p \in granted /\ May(p)
            /\ issued' = issued \cup {p} /\ Step("issue", p, p = owner /\ May(p))
            /\ UNCHANGED <<state, owner, alive, started, traces, signed, allowed, granted, pages>>
\* The machine, or whoever has copied them, calls AWS with the credentials.
Call(p) == /\ p \in issued /\ May(p)
           /\ Step("call", p, May(p) /\ Up /\ p = owner)
           /\ UNCHANGED <<state, owner, alive, started, traces, signed, allowed, granted, issued, pages>>

SignOut(p) == /\ p \in signed /\ signed' = signed \ {p} /\ issued' = issued \ {p} /\ Quiet
              /\ UNCHANGED <<state, owner, alive, started, traces, allowed, granted, pages>>
SignIn(p) == /\ p \notin signed /\ signed' = signed \cup {p} /\ Quiet
             /\ UNCHANGED <<state, owner, alive, started, traces, allowed, granted, issued, pages>>
Revoke(p) == /\ p \in allowed /\ allowed' = allowed \ {p} /\ Quiet
             /\ UNCHANGED <<state, owner, alive, started, traces, signed, granted, issued, pages>>

Next == \/ Launched \/ Fail \/ Clean
        \/ \E p \in People : \/ Start(p) \/ Join(p) \/ TakeOver(p) \/ StopNow(p) \/ Attach(p) \/ Use(p)
                             \/ Leave(p) \/ Issue(p) \/ Call(p) \/ SignOut(p) \/ SignIn(p) \/ Revoke(p)

TypeOK == /\ state \in {"none", "creating", "running", "stopping"} /\ owner \in People \cup {Nobody}
          /\ alive \subseteq 1..Starts /\ started \in 0..Starts
          /\ traces \subseteq People /\ signed \subseteq People /\ allowed \subseteq People
          /\ granted \subseteq People /\ issued \subseteq People /\ pages \subseteq People
OneMachine == Cardinality(alive) <= 1
OnlyTheOpener == /\ pages \subseteq {owner} /\ granted \subseteq {owner} /\ issued \subseteq {owner}
                 /\ last.event \in {"attach", "use", "stop"} => last.right
CredentialsEnd == /\ last.event \in {"issue", "call"} => last.right
                  /\ issued \subseteq signed /\ (~Up => issued = {})
UseKeepsMachine == last.event = "takeover" => last.right
NothingLeft == /\ last.event = "start" => last.right
               /\ state = "none" => alive = {} /\ traces = {} /\ pages = {}
=============================================================================
