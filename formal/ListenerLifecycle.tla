---------------- MODULE ListenerLifecycle ----------------
EXTENDS Naturals, FiniteSets
\* docs/formal-listener-lifecycle.md names what each part stands for.
Ports == {1,2}
Jobs == {1,2}
Malformed == {"syn-payload","syn-flags","bad-tuple","bad-parse"}
Kinds == {"syn","changed-syn","data"} \cup Malformed
VARIABLES phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,
                bytes,chargedFrames,chargedBytes,calls,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,shutdown,destroyed,reserved,workers,admissionViolation,
                pendingViolation
vars == <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,
                bytes,chargedFrames,chargedBytes,calls,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,shutdown,destroyed,reserved,workers,admissionViolation,
                pendingViolation>>
Active == phase = "ready" /\ ~cancelled /\ now < 1
Accepting == {j \in Jobs: calls[j] \in {"pending","again"}}
Debts == Accepting \cup {j \in Jobs: calls[j] \in {"registered","cleanup","reset-attempted"}}
Owned == {j \in Jobs: conns[j] \in {"open","closed-flag","reset-attempted"}}
Held(p) == p \in tcp \cup open
Sessions == {p \in attempts: Held(p) /\ p \notin closed}
Init ==
 /\ phase = "new" /\ cancelled = FALSE /\ now = 0
 /\ attempts = {} /\ sequences = [p \in Ports |-> 0] /\ firstSequences = [p \in Ports |-> 0]
 /\ sealed = {} /\ tcp = {} /\ open = {} /\ closed = {}
 /\ frames = 0 /\ bytes = 0 /\ chargedFrames = 0 /\ chargedBytes = 0
 /\ calls = [j \in Jobs |-> "unused"] /\ conns = [j \in Jobs |-> "absent"] /\ port = [j \in Jobs |-> 0]
 /\ everConns = {} /\ returnedConns = {} /\ resetCalls = {} /\ resetConns = {} /\ deadlines = [j \in Jobs |-> 0]
 /\ shutdown = FALSE /\ destroyed = FALSE /\ reserved = FALSE /\ workers = 1
 /\ admissionViolation = FALSE /\ pendingViolation = FALSE
Witness(k,ok,valid) ==
 /\ admissionViolation' = (admissionViolation \/ (ok /\ (~Active \/ ~valid)))
 /\ pendingViolation' = (pendingViolation \/ (k = "accept-start" /\ ok /\ Accepting # {}))
Create ==
 /\ phase = "new" /\ phase' = "ready" /\ reserved' = TRUE /\ workers' = workers+1
 /\ UNCHANGED <<cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,bytes,
                chargedFrames,chargedBytes,calls,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,shutdown,destroyed,admissionViolation,pendingViolation>>
Tick ==
 /\ Active /\ now' = 1
 /\ UNCHANGED <<phase,cancelled,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,bytes,
                chargedFrames,chargedBytes,calls,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,shutdown,destroyed,reserved,workers,admissionViolation,
                pendingViolation>>
NextWindow ==
 /\ Active
 /\ frames' = 0 /\ bytes' = 0 /\ chargedFrames' = 0 /\ chargedBytes' = 0
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,calls,
                conns,port,everConns,returnedConns,resetCalls,resetConns,deadlines,shutdown,destroyed,
                reserved,workers,admissionViolation,pendingViolation>>
\* TCP lets go of a port: the handshake failed, the peer reset it or the close ended.
TCPRelease(p) ==
 /\ Active /\ p \in tcp /\ tcp' = tcp \ {p}
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,open,closed,frames,bytes,
                chargedFrames,chargedBytes,calls,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,shutdown,destroyed,reserved,workers,admissionViolation,
                pendingViolation>>
\* The port table makes room.
Forget(p) ==
 /\ Active /\ p \in attempts /\ ~Held(p)
 /\ attempts' = attempts \ {p} /\ sealed' = sealed \ {p} /\ closed' = closed \ {p}
 /\ sequences' = [sequences EXCEPT ![p] = 0] /\ firstSequences' = [firstSequences EXCEPT ![p] = 0]
 /\ UNCHANGED <<phase,cancelled,now,tcp,open,frames,bytes,chargedFrames,chargedBytes,calls,conns,port,
                everConns,returnedConns,resetCalls,resetConns,deadlines,shutdown,destroyed,reserved,
                workers,admissionViolation,pendingViolation>>
\* The sequence number that an attempt starts with is 1; a changed SYN has another one.
Sequence(k) == IF k = "changed-syn" THEN 2 ELSE 1
\* Independent of the guards below: whose the port is, from the connections themselves.
SpecOwned(p) == p \in tcp \/ (\E j \in everConns \ returnedConns: port[j] = p)
SpecInject(p,k) ==
 CASE k = "data" -> p \in attempts
   [] k \in {"syn","changed-syn"} ->
       \/ p \in attempts /\ p \notin sealed /\ firstSequences[p] = Sequence(k)
       \/ ~SpecOwned(p) /\ (\A q \in attempts \ {p}: SpecOwned(q) => q \in closed)
   [] OTHER -> FALSE
Inject(p,k,size) ==
 /\ Active
 /\ LET oversized == size > 2
        fits == ~oversized /\ frames < 2 /\ bytes+size <= 3
        malformed == k \in {"syn-payload","syn-flags","bad-tuple","bad-parse"}
        repeated == k # "data" /\ p \in attempts /\ p \notin sealed /\ sequences[p] = Sequence(k)
        fresh == k # "data" /\ ~repeated /\ ~Held(p) /\ Cardinality(Sessions \ {p}) < 1
        ok == fits /\ ~malformed /\ (repeated \/ fresh \/ (k = "data" /\ p \in attempts))
        new == ok /\ fresh
    IN /\ frames' = frames + (IF fits THEN 1 ELSE 0)
       /\ bytes' = bytes + (IF fits THEN size ELSE 0)
       /\ chargedFrames' = chargedFrames + (IF fits THEN 1 ELSE 0)
       /\ chargedBytes' = chargedBytes + (IF fits THEN size ELSE 0)
       /\ attempts' = IF new THEN attempts \cup {p} ELSE attempts
       /\ sequences' = IF new THEN [sequences EXCEPT ![p] = 1] ELSE sequences
       /\ firstSequences' = IF new THEN [firstSequences EXCEPT ![p] = 1] ELSE firstSequences
       /\ tcp' = IF new THEN tcp \cup {p} ELSE tcp
       /\ sealed' = IF new THEN sealed \ {p} ELSE IF ok /\ k = "data" THEN sealed \cup {p} ELSE sealed
       /\ closed' = IF new THEN closed \ {p} ELSE closed
       /\ cancelled' = (oversized \/ (fits /\ malformed))
       /\ Witness("inject",ok,SpecInject(p,k))
 /\ UNCHANGED <<phase,now,open,calls,conns,port,everConns,returnedConns,resetCalls,resetConns,deadlines,
                shutdown,destroyed,reserved,workers>>
Output(p,valid,size) ==
 /\ Active
 /\ LET fits == frames < 2 /\ bytes+size <= 3
        ok == fits /\ valid /\ p \in attempts
    IN /\ frames' = frames + (IF fits THEN 1 ELSE 0)
       /\ bytes' = bytes + (IF fits THEN size ELSE 0)
       /\ chargedFrames' = chargedFrames + (IF fits THEN 1 ELSE 0)
       /\ chargedBytes' = chargedBytes + (IF fits THEN size ELSE 0)
       /\ cancelled' = (fits /\ ~valid)
       /\ Witness("output",ok,valid /\ p \in attempts)
 /\ UNCHANGED <<phase,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,calls,conns,port,
                everConns,returnedConns,resetCalls,resetConns,deadlines,shutdown,destroyed,reserved,
                workers>>
AcceptStart(j) ==
 /\ Active /\ Accepting = {} /\ calls[j] = "unused"
 /\ calls' = [calls EXCEPT ![j] = "pending"]
 /\ Witness("accept-start",TRUE,TRUE)
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,
                bytes,chargedFrames,chargedBytes,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,shutdown,destroyed,reserved,workers>>
AcceptReturn(j,p,rawOK) ==
 /\ calls[j] = "pending"
 /\ LET ends == ~Active \/ ~rawOK
        ok == ~ends /\ p \in attempts /\ p \notin open \cup closed /\ Held(p) /\ Cardinality(Owned) < 1
    IN /\ calls' = [calls EXCEPT ![j] = IF ok THEN "registered" ELSE IF ends THEN "cleanup" ELSE "again"]
       /\ conns' = IF ok THEN [conns EXCEPT ![j] = "open"] ELSE conns
       /\ port' = IF ok THEN [port EXCEPT ![j] = p] ELSE port
       /\ open' = IF ok THEN open \cup {p} ELSE open
       /\ everConns' = IF ok THEN everConns \cup {j} ELSE everConns
       /\ sealed' = IF ok THEN sealed \cup {p} ELSE sealed
       /\ Witness("accept-return",ok,rawOK /\ p \in attempts /\ p \in tcp /\ everConns = returnedConns)
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,tcp,closed,frames,bytes,
                chargedFrames,chargedBytes,returnedConns,resetCalls,resetConns,deadlines,shutdown,
                destroyed,reserved,workers>>
AcceptComplete(j) ==
 /\ calls[j] = "registered" /\ calls' = [calls EXCEPT ![j] = "accepted"]
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,
                bytes,chargedFrames,chargedBytes,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,shutdown,destroyed,reserved,workers,admissionViolation,
                pendingViolation>>
\* A connection that no attempt owns is closed, and the same call waits for the next one.
Again(j) ==
 /\ calls[j] = "again" /\ calls' = [calls EXCEPT ![j] = "pending"]
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,
                bytes,chargedFrames,chargedBytes,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,shutdown,destroyed,reserved,workers,admissionViolation,
                pendingViolation>>
CleanupTimer(j) ==
 /\ calls[j] = "cleanup" /\ calls' = [calls EXCEPT ![j] = "reset-attempted"] /\ resetCalls' = resetCalls \cup {j}
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,
                bytes,chargedFrames,chargedBytes,conns,port,everConns,returnedConns,resetConns,
                deadlines,shutdown,destroyed,reserved,workers,admissionViolation,pendingViolation>>
CleanupReturn(j) ==
 /\ calls[j] = "reset-attempted" /\ calls' = [calls EXCEPT ![j] = "returned"]
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,
                bytes,chargedFrames,chargedBytes,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,shutdown,destroyed,reserved,workers,admissionViolation,
                pendingViolation>>
ConnectionClose(j) ==
 /\ conns[j] = "open" /\ conns' = [conns EXCEPT ![j] = "closed-flag"] /\ closed' = closed \cup {port[j]}
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,frames,bytes,
                chargedFrames,chargedBytes,calls,port,everConns,returnedConns,resetCalls,resetConns,
                deadlines,shutdown,destroyed,reserved,workers,admissionViolation,pendingViolation>>
ConnectionTimer(j) ==
 /\ conns[j] = "closed-flag" /\ conns' = [conns EXCEPT ![j] = "reset-attempted"] /\ resetConns' = resetConns \cup {j}
 /\ deadlines' = [deadlines EXCEPT ![j] = 0]
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,
                bytes,chargedFrames,chargedBytes,calls,port,everConns,returnedConns,resetCalls,shutdown,
                destroyed,reserved,workers,admissionViolation,pendingViolation>>
\* The raw close may have returned an error; the slot is free all the same.
ConnectionReturn(j,error) ==
 /\ conns[j] = "reset-attempted"
 /\ conns' = [conns EXCEPT ![j] = "returned"]
 /\ open' = open \ {port[j]} /\ returnedConns' = returnedConns \cup {j} /\ port' = [port EXCEPT ![j] = 0]
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,closed,frames,bytes,
                chargedFrames,chargedBytes,calls,everConns,resetCalls,resetConns,deadlines,shutdown,
                destroyed,reserved,workers,admissionViolation,pendingViolation>>
Deadline(j,requested) ==
 /\ Active /\ conns[j] = "open" /\ deadlines[j] = 0
 /\ deadlines' = [deadlines EXCEPT ![j] = IF requested = 0 \/ requested > 1 THEN 1 ELSE requested]
 /\ Witness("deadline",TRUE,TRUE)
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,
                bytes,chargedFrames,chargedBytes,calls,conns,port,everConns,returnedConns,resetCalls,
                resetConns,shutdown,destroyed,reserved,workers>>
CloseStart ==
 /\ phase = "ready" /\ phase' = "closing" /\ cancelled' = TRUE
 /\ UNCHANGED <<now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,bytes,chargedFrames,
                chargedBytes,calls,conns,port,everConns,returnedConns,resetCalls,resetConns,deadlines,
                shutdown,destroyed,reserved,workers,admissionViolation,pendingViolation>>
Shutdown ==
 /\ phase = "closing" /\ ~shutdown /\ shutdown' = TRUE
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,
                bytes,chargedFrames,chargedBytes,calls,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,destroyed,reserved,workers,admissionViolation,pendingViolation>>
Destroy ==
 /\ phase = "closing" /\ shutdown /\ Debts = {} /\ Owned = {} /\ ~destroyed
 /\ destroyed' = TRUE
 /\ UNCHANGED <<phase,cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,
                bytes,chargedFrames,chargedBytes,calls,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,shutdown,reserved,workers,admissionViolation,pendingViolation>>
Release ==
 /\ phase = "closing" /\ destroyed /\ reserved
 /\ reserved' = FALSE /\ workers' = workers-1 /\ phase' = "released"
 /\ UNCHANGED <<cancelled,now,attempts,sequences,firstSequences,sealed,tcp,open,closed,frames,bytes,
                chargedFrames,chargedBytes,calls,conns,port,everConns,returnedConns,resetCalls,
                resetConns,deadlines,shutdown,destroyed,admissionViolation,pendingViolation>>
Next ==
 \/ Create \/ Tick \/ NextWindow \/ CloseStart \/ Shutdown \/ Destroy \/ Release
 \/ (\E p \in Ports: TCPRelease(p) \/ Forget(p))
 \/ (Active /\ (\E p \in Ports,k \in Kinds,size \in {1,2,4}: Inject(p,k,size)))
 \/ (Active /\ (\E p \in Ports,valid \in BOOLEAN,size \in {1,2}: Output(p,valid,size)))
 \/ \E j \in Jobs: AcceptStart(j) \/ AcceptComplete(j) \/ Again(j)
      \/ CleanupTimer(j) \/ CleanupReturn(j) \/ ConnectionClose(j) \/ ConnectionTimer(j)
      \/ (\E p \in Ports,ok \in BOOLEAN: AcceptReturn(j,p,ok))
      \/ (\E error \in BOOLEAN: ConnectionReturn(j,error))
      \/ (\E requested \in {0,1,2}: Deadline(j,requested))
SequenceRetention == \A p \in attempts: sequences[p] = firstSequences[p]
AttemptRetention == {port[j]: j \in everConns \ returnedConns} \subseteq attempts /\ tcp \cup sealed \cup closed \subseteq attempts
SessionBound == Cardinality({p \in attempts: SpecOwned(p) /\ p \notin closed}) <= 1
OwnerRetention == Owned = everConns \ returnedConns /\ open = {port[j]: j \in Owned} /\ Cardinality(Owned) <= 1
OnePendingAccept == Cardinality(Accepting) <= 1
BudgetAccounting == frames = chargedFrames /\ bytes = chargedBytes /\ frames <= 2 /\ bytes <= 3
NoLateAdmission == ~admissionViolation
OneAcceptAdmission == ~pendingViolation
JoinBeforeDestroy == destroyed => shutdown /\ Debts = {} /\ everConns = returnedConns /\ phase \in {"closing","released"}
CapacityAfterJoin == phase = "released" => destroyed /\ Debts = {} /\ everConns = returnedConns
SharedCapacity == workers = 1 + (IF reserved THEN 1 ELSE 0)
NoEarlyRelease == phase \in {"ready","closing"} => reserved
TimerResetAttempted == (\A j \in Jobs: calls[j] = "returned" => j \in resetCalls)
 /\ returnedConns \subseteq resetConns
BoundedDeadline == \A j \in Jobs: deadlines[j] \in {0,1}
=============================================================================
