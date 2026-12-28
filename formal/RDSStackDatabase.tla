------------------------- MODULE RDSStackDatabase -------------------------
\* The DB instance of a stack. Its engine runs in the virtual machine of the same
\* stack: the machine asks for the settings, starts the engine and reports it.
\* Another machine and a request of the RDS API try to change the instance too.
EXTENDS Naturals
Machines == {"own", "other"}
Changes == {"stop", "delete"}
VARIABLES stack, db, machine, given, engine, bad
vars == <<stack, db, machine, given, engine, bad>>
\* engine is the process in the machine, which the simulator cannot see: it is
\* the oracle of the status that the simulator stores in db.
Init == /\ stack = "none" /\ db = "none" /\ machine = "off"
        /\ given = FALSE /\ engine = FALSE /\ bad = {}

Create == /\ stack = "none" /\ stack' = "creating" /\ db' = "creating"
          /\ UNCHANGED <<machine, given, engine, bad>>
Launch == /\ stack = "creating" /\ machine = "off" /\ machine' = "booting"
          /\ UNCHANGED <<stack, db, given, engine, bad>>
\* A machine gets the settings of the database of its own stack, and only until
\* the engine was reported.
Settings(m) ==
    /\ machine \in {"booting", "ready"} /\ db = "creating" /\ m = "own"
    /\ given' = TRUE
    /\ bad' = IF m # "own" \/ db # "creating" THEN bad \cup {"settings"} ELSE bad
    /\ UNCHANGED <<stack, db, machine, engine>>
StartEngine == /\ machine \in {"booting", "ready"} /\ given /\ ~engine /\ engine' = TRUE
               /\ UNCHANGED <<stack, db, machine, given, bad>>
Report(m) ==
    /\ machine \in {"booting", "ready"} /\ db = "creating" /\ m = "own"
    /\ (m = "own" => engine)
    /\ db' = "available"
    /\ bad' = IF m = "own" /\ engine THEN bad ELSE bad \cup {"report"}
    /\ UNCHANGED <<stack, machine, given, engine>>
\* The agent of the machine answers, whatever the engine does.
MachineReady == /\ machine = "booting" /\ machine' = "ready"
                /\ UNCHANGED <<stack, db, given, engine, bad>>
Complete == /\ stack = "creating" /\ machine = "ready" /\ db = "available"
            /\ stack' = "complete"
            /\ bad' = IF db # "available" THEN bad \cup {"complete"} ELSE bad
            /\ UNCHANGED <<db, machine, given, engine>>
\* The time limit of the engine, or a machine that ended by itself.
Fail == /\ stack = "creating" /\ stack' = "removing"
        /\ UNCHANGED <<db, machine, given, engine, bad>>
MachineEnds == /\ machine \in {"booting", "ready"} /\ machine' = "ended" /\ engine' = FALSE
               /\ UNCHANGED <<stack, db, given, bad>>
Delete == /\ stack = "complete" /\ stack' = "removing"
          /\ UNCHANGED <<db, machine, given, engine, bad>>
StopMachine == /\ stack = "removing" /\ machine # "off" /\ machine' = "off" /\ engine' = FALSE
               /\ UNCHANGED <<stack, db, given, bad>>
Remove == /\ stack = "removing" /\ machine = "off"
          /\ stack' = "gone" /\ db' = "none"
          /\ UNCHANGED <<machine, given, engine, bad>>
\* A request of the RDS API that names the instance. The stack owns it.
Request(change) ==
    /\ db # "none" /\ stack = "none"
    /\ db' = IF change = "delete" THEN "none" ELSE "stopped"
    /\ UNCHANGED <<stack, machine, given, engine, bad>>
Next == \/ Create \/ Launch \/ StartEngine \/ MachineReady \/ Complete \/ Fail
        \/ MachineEnds \/ Delete \/ StopMachine \/ Remove
        \/ \E m \in Machines: Settings(m) \/ Report(m)
        \/ \E change \in Changes: Request(change)
Spec == Init /\ [][Next]_vars

TypeOK == /\ stack \in {"none", "creating", "complete", "removing", "gone"}
          /\ db \in {"none", "creating", "available", "stopped"}
          /\ machine \in {"off", "booting", "ready", "ended"}
          /\ given \in BOOLEAN /\ engine \in BOOLEAN
          /\ bad \subseteq {"settings", "report", "complete"}
\* available is what the machine of the stack reported about a running engine.
AvailableIsReported == "report" \notin bad
\* The password leaves the simulator only to the machine of the stack, and no
\* longer once the participants work there.
SettingsStayPrivate == "settings" \notin bad
CompleteHasDatabase == "complete" \notin bad
\* Nothing but the stack ends its database.
StackOwnsDatabase == stack \in {"creating", "complete"} => db \in {"creating", "available"}
NothingOutlivesStack == stack = "gone" => db = "none" /\ machine = "off" /\ ~engine
=============================================================================
