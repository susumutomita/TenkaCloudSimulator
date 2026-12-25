------------------------ MODULE ClaudePlatformFiles ------------------------
\* Workspaces and uploaded files of one team on Claude Platform on AWS.
\* Expired files are removed by the next successful file operation, not by a clock.
VARIABLES state, files, last
vars == <<state, files, last>>
Workspaces == {"default", "red", "blue"}
Files == {"f1", "f2"}
FileOperations == {"upload", "read", "delete"}
None == [in |-> "none", age |-> "live", bytes |-> FALSE]

Init ==
 /\ state = [w \in Workspaces |-> IF w = "default" THEN "active" ELSE "absent"]
 /\ files = [f \in Files |-> None]
 /\ last = [op |-> "start", allowed |-> TRUE, result |-> "ok", workspace |-> "none", owner |-> "none", changed |-> FALSE]

Swept == [f \in Files |->
 IF files[f].age = "old" THEN None
 ELSE IF files[f].age = "expired" THEN [files[f] EXCEPT !.bytes = FALSE]
 ELSE files[f]]

\* The permission comes first, so a denial does not show what exists.
Gate(w, allowed) ==
 IF ~allowed THEN "denied"
 ELSE IF state[w] = "absent" THEN "missing"
 ELSE IF state[w] = "archived" THEN "archived"
 ELSE "ok"

FileOperation(op, f, w, allowed) ==
 LET found == Swept[f].in = w
     result == IF Gate(w, allowed) # "ok" THEN Gate(w, allowed)
               ELSE IF op # "upload" /\ ~found THEN "missing"
               ELSE "ok"
     written == CASE op = "upload" -> [Swept EXCEPT ![f] = [in |-> w, age |-> "live", bytes |-> TRUE]]
                  [] op = "delete" -> [Swept EXCEPT ![f] = None]
                  [] OTHER -> Swept
 IN /\ op = "upload" => files[f].in = "none"  \* A new file has a new ID.
    /\ files' = IF result = "ok" THEN written ELSE files
    /\ last' = [op |-> op, allowed |-> allowed, result |-> result, workspace |-> w, owner |-> files[f].in, changed |-> files' # files]
    /\ UNCHANGED state

Create(w, allowed) ==
 /\ state[w] = "absent"
 /\ state' = IF allowed THEN [state EXCEPT ![w] = "active"] ELSE state
 /\ last' = [op |-> "create", allowed |-> allowed, result |-> IF allowed THEN "ok" ELSE "denied", workspace |-> w, owner |-> "none", changed |-> FALSE]
 /\ UNCHANGED files

Archive(w, allowed) ==
 LET result == IF Gate(w, allowed) # "ok" THEN Gate(w, allowed) ELSE IF w = "default" THEN "refused" ELSE "ok"
 IN /\ state' = IF result = "ok" THEN [state EXCEPT ![w] = "archived"] ELSE state
    /\ files' = IF result = "ok" THEN [f \in Files |-> IF files[f].in = w THEN None ELSE files[f]] ELSE files
    /\ last' = [op |-> "archive", allowed |-> allowed, result |-> result, workspace |-> w, owner |-> "none", changed |-> files' # files]

Clock(f) ==
 /\ files[f].in # "none" /\ files[f].age # "old"
 /\ files' = [files EXCEPT ![f].age = IF @ = "live" THEN "expired" ELSE "old"]
 /\ last' = [op |-> "clock", allowed |-> TRUE, result |-> "ok", workspace |-> "none", owner |-> "none", changed |-> TRUE]
 /\ UNCHANGED state

Next ==
 \/ \E op \in FileOperations, f \in Files, w \in Workspaces, allowed \in BOOLEAN: FileOperation(op, f, w, allowed)
 \/ \E w \in Workspaces, allowed \in BOOLEAN: Create(w, allowed) \/ Archive(w, allowed)
 \/ \E f \in Files: Clock(f)

TypeOK ==
 /\ state \in [Workspaces -> {"absent", "active", "archived"}]
 /\ files \in [Files -> [in: Workspaces \cup {"none"}, age: {"live", "expired", "old"}, bytes: BOOLEAN]]
AuthorizationFirst == ~last.allowed => last.result = "denied"
RefusalKeepsFiles == last.result # "ok" => ~last.changed
OwnFilesOnly == last.op \in {"read", "delete"} /\ last.result = "ok" => last.owner = last.workspace
FilesNeedActiveWorkspace == \A f \in Files: files[f].in # "none" => state[files[f].in] = "active"
ExpiredFilesGo == last.op \in FileOperations /\ last.result = "ok" =>
 \A f \in Files: files[f].age # "old" /\ (files[f].age = "expired" => ~files[f].bytes)
DefaultStays == state["default"] = "active"
=============================================================================
