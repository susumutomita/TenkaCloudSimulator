---- MODULE AppStreamProvisioning ----
\* Amazon WorkSpaces Applications in two Regions with one fleet, one stack and
\* one user-pool user each: Elastic fleet creation (refused with an image or
\* without iam:PassRole), fleet-stack and user-stack associations, deletes that
\* refuse or cascade, and a user pool that sends no email. Every start of a
\* fleet fails, so no fleet leaves STOPPED and no streaming session exists. A
\* refused request changes nothing; a request touches only its own Region.
EXTENDS Naturals

Regions == {"r1", "r2"}
FleetStates == {"none", "STOPPED", "STARTING", "RUNNING"}
Ops == {"init", "fleet", "stack", "user", "associate", "assign", "start"}

VARIABLES fleet, stack, user, fleetStack, userStack, sessions, last
vars == <<fleet, stack, user, fleetStack, userStack, sessions, last>>

Touched == {x \in Regions : fleet'[x] # fleet[x] \/ stack'[x] # stack[x] \/ user'[x] # user[x]
                             \/ fleetStack'[x] # fleetStack[x] \/ userStack'[x] # userStack[x] \/ sessions'[x] # sessions[x]}

\* accepted restates the refusal conditions from the request alone, so a
\* handler that drops a guard is observed by RefusedChangesNothing.
Done(op, r, accepted) == last' = [op |-> op, region |-> r, accepted |-> accepted, changed |-> Touched]

Init == /\ fleet = [r \in Regions |-> "none"]
        /\ stack = [r \in Regions |-> FALSE]
        /\ user = [r \in Regions |-> FALSE]
        /\ fleetStack = [r \in Regions |-> FALSE]
        /\ userStack = [r \in Regions |-> FALSE]
        /\ sessions = [r \in Regions |-> 0]
        /\ last = [op |-> "init", region |-> "r1", accepted |-> TRUE, changed |-> {}]

Keep(vs) == UNCHANGED vs

CreateFleet(r, allowed, passRole, image) ==
    LET ok == allowed /\ passRole /\ ~image /\ fleet[r] = "none" IN
    /\ fleet' = IF ok THEN [fleet EXCEPT ![r] = "STOPPED"] ELSE fleet
    /\ Keep(<<stack, user, fleetStack, userStack, sessions>>)
    /\ Done("fleet", r, allowed /\ passRole /\ ~image /\ fleet[r] = "none")

\* A fleet that is associated with a stack cannot be deleted.
DeleteFleet(r, allowed) ==
    LET ok == allowed /\ fleet[r] # "none" /\ ~fleetStack[r] IN
    /\ fleet' = IF ok THEN [fleet EXCEPT ![r] = "none"] ELSE fleet
    /\ Keep(<<stack, user, fleetStack, userStack, sessions>>)
    /\ Done("fleet", r, allowed /\ fleet[r] # "none" /\ ~fleetStack[r])

CreateStack(r, allowed) ==
    LET ok == allowed /\ ~stack[r] IN
    /\ stack' = IF ok THEN [stack EXCEPT ![r] = TRUE] ELSE stack
    /\ Keep(<<fleet, user, fleetStack, userStack, sessions>>)
    /\ Done("stack", r, allowed /\ ~stack[r])

\* A stack with an associated fleet cannot be deleted; its user assignments go with it.
DeleteStack(r, allowed) ==
    LET ok == allowed /\ stack[r] /\ ~fleetStack[r] IN
    /\ stack' = IF ok THEN [stack EXCEPT ![r] = FALSE] ELSE stack
    /\ userStack' = IF ok THEN [userStack EXCEPT ![r] = FALSE] ELSE userStack
    /\ Keep(<<fleet, user, fleetStack, sessions>>)
    /\ Done("stack", r, allowed /\ stack[r] /\ ~fleetStack[r])

Associate(r, allowed, on) ==
    LET ok == allowed /\ fleet[r] # "none" /\ stack[r] IN
    /\ fleetStack' = IF ok THEN [fleetStack EXCEPT ![r] = on] ELSE fleetStack
    /\ Keep(<<fleet, stack, user, userStack, sessions>>)
    /\ Done("associate", r, allowed /\ fleet[r] # "none" /\ stack[r])

\* No welcome email is sent, so only a SUPPRESS create is accepted.
CreateUser(r, allowed, suppress) ==
    LET ok == allowed /\ suppress /\ ~user[r] IN
    /\ user' = IF ok THEN [user EXCEPT ![r] = TRUE] ELSE user
    /\ Keep(<<fleet, stack, fleetStack, userStack, sessions>>)
    /\ Done("user", r, allowed /\ suppress /\ ~user[r])

DeleteUser(r, allowed) ==
    LET ok == allowed /\ user[r] IN
    /\ user' = IF ok THEN [user EXCEPT ![r] = FALSE] ELSE user
    /\ userStack' = IF ok THEN [userStack EXCEPT ![r] = FALSE] ELSE userStack
    /\ Keep(<<fleet, stack, fleetStack, sessions>>)
    /\ Done("user", r, allowed /\ user[r])

\* A batch item for a missing stack or user is reported, not applied.
Assign(r, allowed, on) ==
    LET ok == allowed /\ stack[r] /\ user[r] IN
    /\ userStack' = IF ok THEN [userStack EXCEPT ![r] = on] ELSE userStack
    /\ Keep(<<fleet, stack, user, fleetStack, sessions>>)
    /\ Done("assign", r, allowed)

\* A successful start, which never happens: there are no streaming instances, so
\* StartFleet only records a fleet error, which this model leaves out.
StartFleet(r) ==
    /\ FALSE
    /\ fleet' = [fleet EXCEPT ![r] = "RUNNING"]
    /\ sessions' = [sessions EXCEPT ![r] = 1]
    /\ Keep(<<stack, user, fleetStack, userStack>>)
    /\ Done("start", r, TRUE)

Next == \E r \in Regions, a \in BOOLEAN, b \in BOOLEAN, c \in BOOLEAN :
          \/ CreateFleet(r, a, b, c) \/ DeleteFleet(r, a)
          \/ CreateStack(r, a) \/ DeleteStack(r, a)
          \/ Associate(r, a, b)
          \/ CreateUser(r, a, b) \/ DeleteUser(r, a)
          \/ Assign(r, a, b)
          \/ StartFleet(r)

TypeOK == /\ fleet \in [Regions -> FleetStates]
          /\ stack \in [Regions -> BOOLEAN] /\ user \in [Regions -> BOOLEAN]
          /\ fleetStack \in [Regions -> BOOLEAN] /\ userStack \in [Regions -> BOOLEAN]
          /\ sessions \in [Regions -> 0..1]
          /\ last.op \in Ops /\ last.region \in Regions /\ last.accepted \in BOOLEAN /\ last.changed \subseteq Regions

NoStreaming == \A r \in Regions : fleet[r] \in {"none", "STOPPED"} /\ sessions[r] = 0

RefusedChangesNothing == ~last.accepted => last.changed = {}

RegionIsolation == last.changed \subseteq {last.region}

FleetStackHasBoth == \A r \in Regions : fleetStack[r] => fleet[r] # "none" /\ stack[r]

UserStackHasBoth == \A r \in Regions : userStack[r] => user[r] /\ stack[r]
====
