-------------------------- MODULE GatewayMethods --------------------------
EXTENDS Naturals
\* One stack and two physical (REST API, path, verb) addresses. A callback
\* can change settings at its address or create a replacement at the other.
\* current is the published identity, retired the address awaiting Delete.
Addresses == {1,2}
Rows == {{200},{200,400}}
Method(codes,mode) == [responses |-> codes, integration |-> mode, replies |-> codes]
Settings == {Method(c,m) : c \in Rows, m \in {1,2}}
Empty == Method({},0)
Fresh == [current |-> 0, retired |-> 0, methods |-> [i \in Addresses |-> Empty]]
Deletes == {"remove","cleanup"}
Creates == {"create","replace"}

VARIABLES stack, phase, call, putMethod, putResponses
vars == <<stack,phase,call,putMethod,putResponses>>
Request(op,key,want,fault) ==
    [op |-> op, key |-> key, want |-> want, fault |-> fault, failed |-> FALSE, before |-> stack]
Init ==
    /\ stack = Fresh /\ phase = "ready"
    /\ call = Request("idle",1,Empty,"none")
    /\ putMethod = FALSE /\ putResponses = {}

\* Non-selected stacks are passed to the emulator. Other cases model a
\* rejected template or callback before the first modifying API request.
Guards == {"emulator","invalid","seal","inactive","foreign","denied","drift"}
Faults(op) == Guards \cup {"none"} \cup (IF op \in Creates THEN {"occupied"} ELSE {})
Route(f) ==
    IF f = "emulator" THEN "forward"
    ELSE IF f # "invalid" /\ f # "seal" /\ f # "inactive" /\ f # "foreign"
         /\ f # "denied" /\ f # "drift" /\ f # "occupied"
    THEN "admitted" ELSE "refused"

Begin(op,k,w) ==
    /\ \E f \in Faults(op) :
        /\ call' = Request(op,k,w,f)
        /\ phase' = Route(f)
    /\ putMethod' = FALSE /\ putResponses' = {}
    /\ UNCHANGED stack

\* Stack operations are serialized. A later unrelated change can revisit
\* exactly the same method. It must not issue a second PutMethod.
Receive ==
    /\ phase = "ready"
    /\ IF stack.retired # 0 THEN Begin("cleanup",stack.retired,Empty)
       ELSE IF stack.current = 0 THEN \E w \in Settings : Begin("create",1,w)
       ELSE \/ Begin("remove",stack.current,Empty)
            \/ \E w \in Settings :
                \/ Begin("update",stack.current,w)
                \/ Begin("replace",3-stack.current,w)

Old == call.before
Key == call.key
Wanted == call.want
Prior == Old.methods[Key]
Drop ==
    /\ phase = "admitted" /\ call.op \in Deletes
    /\ stack' = IF call.op = "cleanup"
                THEN [stack EXCEPT !.retired = 0, !.methods[Key] = Empty]
                ELSE [stack EXCEPT !.current = 0, !.methods[Key] = Empty]
    /\ phase' = "success"
    /\ UNCHANGED <<call,putMethod,putResponses>>

\* Only missing statuses need PutMethodResponse. A PutIntegration replaces
\* the integration, including its responses, even on an existing method.
Repeat ==
    /\ phase = "admitted" /\ call.op = "update" /\ Prior = Wanted
    /\ phase' = "success" /\ UNCHANGED <<stack,call,putMethod,putResponses>>
Configure ==
    /\ phase = "admitted" /\ call.op \notin Deletes /\ Prior # Wanted
    /\ putMethod' = (Prior = Empty)
    /\ putResponses' = Wanted.responses \ Prior.responses
    /\ stack' = [stack EXCEPT !.methods[Key] = [Wanted EXCEPT !.replies = {}]]
    /\ phase' = "integrated"
    /\ UNCHANGED call
Reinstall ==
    /\ phase = "integrated"
    /\ stack' = [stack EXCEPT !.methods[Key].replies = Wanted.replies]
    /\ phase' = "installed"
    /\ UNCHANGED <<call,putMethod,putResponses>>
Confirm ==
    /\ phase = "installed" /\ stack.methods[Key] = Wanted
    /\ stack' = [stack EXCEPT !.current = Key,
                   !.retired = IF call.op = "replace" THEN Old.current ELSE 0]
    /\ phase' = "success"
    /\ UNCHANGED <<call,putMethod,putResponses>>

\* A failed write or readback may itself encounter a compensation error.
\* That branch ends with an explicit failure and no assumed repair.
Fail ==
    /\ phase \in {"admitted","integrated","installed"}
    /\ \/ /\ stack' = Old /\ phase' = "restored"
       \/ /\ stack' = stack /\ phase' = "unresolved"
    /\ call' = [call EXCEPT !.failed = TRUE]
    /\ UNCHANGED <<putMethod,putResponses>>
Next ==
    \/ Receive \/ Repeat \/ Configure \/ Reinstall \/ Confirm \/ Drop \/ Fail
    \/ /\ phase \in {"success","refused","forward","restored"}
       /\ phase' = "ready" /\ UNCHANGED <<stack,call,putMethod,putResponses>>
    \/ /\ phase = "unresolved" /\ UNCHANGED vars

TypeOK ==
    /\ stack.current \in 0..2 /\ stack.retired \in 0..2 /\ Key \in Addresses
    /\ phase \in {"ready","forward","refused","admitted","integrated","installed",
                  "success","restored","unresolved"}
    /\ putMethod \in BOOLEAN /\ putResponses \subseteq {200,400}
Ownership ==
    phase # "ready" =>
        /\ (phase = "forward") = (call.fault = "emulator")
        /\ (phase = "refused") = (call.fault \notin {"none","emulator"})
        /\ (call.fault # "none" => stack = Old /\ ~putMethod /\ putResponses = {})
NoDuplicate ==
    /\ (putMethod => call.op \in Creates /\ Prior = Empty)
    /\ (Prior = Wanted /\ call.op = "update" => phase \notin {"integrated","installed"})
    /\ putResponses \cap Prior.responses = {}
CompleteWrite ==
    phase \in {"integrated","installed"} =>
        /\ putMethod = (call.op \in Creates)
        /\ Wanted.responses \subseteq (Prior.responses \cup putResponses)
        /\ (phase = "installed" => stack.methods[Key] = Wanted)
NoEarlyHandoff ==
    phase \in {"integrated","installed","unresolved"} =>
        /\ stack.current = Old.current /\ stack.retired = Old.retired
        /\ (call.op = "replace" => stack.methods[Old.current] = Old.methods[Old.current])
Failure ==
    /\ (call.failed => phase \in {"restored","unresolved","ready"})
    /\ (phase = "restored" => stack = Old)
Publication ==
    phase = "success" /\ call.op \notin Deletes =>
        /\ stack.current = Key /\ stack.methods[Key] = Wanted
        /\ (call.op = "update" => Key = Old.current /\ stack.retired = 0)
        /\ (call.op = "replace" => Key # Old.current /\ stack.retired = Old.current
                                  /\ stack.methods[Old.current] = Old.methods[Old.current])
Cleanup ==
    phase = "success" /\ call.op \in Deletes =>
        /\ (call.op = "remove" => stack = Fresh)
        /\ (call.op = "cleanup" =>
             stack = [Old EXCEPT !.retired = 0, !.methods[Old.retired] = Empty])
=============================================================================
