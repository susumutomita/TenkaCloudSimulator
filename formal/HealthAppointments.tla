------------------------- MODULE HealthAppointments -------------------------
EXTENDS Naturals
\* One domain, two visitors and two slots. Zero means no appointment.
\* The operator may reuse one earlier read after any number of intervening
\* operations. Three revision names distinguish current, retained and next.
VARIABLES db, held, last
vars == <<db, held, last>>
Visitors == 1..2
Slots == 1..2
Moving == {"Book", "Reschedule"}
Passive == {"Lookup", "RequestInterpreter"}
Actions == Moving \cup Passive \cup {"Cancel"}
Versioned == Actions \cup {"end"}
Denied == {"participant", "selected", "foreign", "handoff"}
Empty(mode, rev) == [mode |-> mode, slots |-> [v \in Visitors |-> 0],
                     count |-> 0, rev |-> rev]
Gone == Empty("absent", 0)
Ready == Empty("ready", 0)
Idle == [op |-> "idle", who |-> 1, slot |-> 0, fault |-> "none",
         before |-> Gone, saved |-> 0, revision |-> 0,
         ok |-> FALSE, shown |-> {}, entry |-> <<>>]
Init == /\ db = Gone /\ held = 0 /\ last = Idle

Fresh == CHOOSE r \in 1..3 : r # db.rev /\ r # held
Free(s) == \A v \in Visitors : db.slots[v] # s
Permit(op, v, s, revision) ==
    CASE op = "list" -> TRUE
      [] op = "start" -> db.mode = "ready"
      [] db.mode # "active" -> FALSE
      [] op = "get" -> TRUE
      [] revision # db.rev -> FALSE
      [] op = "Book" -> db.slots[v] = 0 /\ Free(s)
      [] op = "Reschedule" -> db.slots[v] # 0 /\ Free(s)
      [] op = "Cancel" -> db.slots[v] # 0
      [] OTHER -> TRUE
After(op,v,s) ==
    CASE op \in Moving -> s
      [] op = "Cancel" -> 0
      [] OTHER -> db.slots[v]
Outcome(op,v) ==
    CASE op = "Book" -> "Booked"
      [] op = "Reschedule" -> "Rescheduled"
      [] op = "Cancel" -> "Cancelled"
      [] op = "Lookup" -> IF db.slots[v] = 0 THEN "NotBooked" ELSE "Found"
      [] OTHER -> "NeedsStaff"
Update(op,v,s) ==
    CASE op = "start" -> Empty("active", Fresh)
      [] op = "end" -> Ready
      [] op \in Actions ->
           [db EXCEPT !.slots[v] = After(op,v,s), !.rev = Fresh,
                      !.count = IF @ < 20 THEN @ + 1 ELSE 20]
      [] OTHER -> db
View(op, result) ==
    CASE op = "list" -> IF result.mode = "absent" THEN {} ELSE {result.mode}
      [] op = "end" -> {}
      [] OTHER -> {result}

Request(op,v,s,r,f) ==
    LET operator == f # "participant" /\ f # "selected" /\ f # "foreign" /\ f # "handoff"
        ok == operator /\ f # "invalid" /\ f # "abort" /\ Permit(op,v,s,r)
        result == IF ok THEN Update(op,v,s) ELSE db
        event == IF ok /\ op \in Actions
                 THEN <<v,op,db.slots[v],result.slots[v],Outcome(op,v)>> ELSE <<>>
    IN /\ last = Idle
       /\ db' = result
       /\ held' = IF ok /\ op = "get" THEN db.rev ELSE held
       /\ last' = [op |-> op, who |-> v, slot |-> s, fault |-> f,
                   before |-> db, saved |-> held, revision |-> r,
                   ok |-> ok, shown |-> IF ok THEN View(op, result) ELSE {}, entry |-> event]
Native(op, result) ==
    /\ last = Idle /\ db' = result /\ UNCHANGED held
    /\ last' = [Idle EXCEPT !.op = op, !.before = db, !.saved = held, !.ok = TRUE]
Next ==
    \/ \E op \in {"list","start","get","end"}, f \in Denied \cup {"none","invalid","abort"} :
         Request(op,1,0,db.rev,f)
    \/ \E op \in Actions, v \in Visitors : \E s \in (IF op \in Moving THEN Slots ELSE {0}) :
         \E r \in {db.rev,held} : Request(op,v,s,r,"none")
    \/ Request("end",1,0,held,"none")
    \/ \E f \in Denied \cup {"invalid","abort"} : Request("Book",1,1,db.rev,f)
    \/ db.mode = "absent" /\ Native("create", Ready)
    \/ db.mode # "absent" /\ Native("drop", Gone)
    \/ Native("restart", db)
    \/ /\ last # Idle /\ last' = Idle /\ UNCHANGED <<db, held>>

Op == last.op
V == last.who
Prior == last.before
Old == Prior.slots[V]
Other == 3 - V
TypeOK ==
    /\ db \in [mode: {"absent","ready","active"}, slots: [Visitors -> 0..2],
               count: 0..20, rev: 0..3]
    /\ held \in 0..3
OperatorOnly == last.fault \in Denied => ~last.ok
AtomicFailure ==
    /\ (last.fault \in {"invalid","abort"} => ~last.ok)
    /\ (~last.ok /\ Op # "idle" =>
          db = Prior /\ held = last.saved /\ last.shown = {} /\ last.entry = <<>>)
CurrentRevision ==
    /\ ((Op \in Versioned /\ last.revision # Prior.rev) => ~last.ok)
    /\ ((last.ok /\ Op \in Actions \cup {"start"}) =>
          db.rev \notin {0, Prior.rev, last.saved})
    /\ (Op # "idle" => held = (IF Op = "get" /\ last.ok THEN Prior.rev ELSE last.saved))
ExclusiveSlot == db.slots[1] = 0 \/ db.slots[1] # db.slots[2]
Admission ==
    (Op \in Actions /\ last.fault = "none" /\ last.revision = Prior.rev) =>
       last.ok = (Prior.mode = "active" /\
          CASE Op \in Passive -> TRUE
            [] Op = "Cancel" -> Old > 0
            [] OTHER -> /\ (Op = "Book") = (Old = 0)
                        /\ last.slot # Old /\ last.slot # Prior.slots[Other])
SlotEffect ==
    (Op \in Actions /\ last.ok) =>
      /\ db.mode = "active" /\ db.slots[Other] = Prior.slots[Other]
      /\ db.slots[V] = (IF Op \in Passive THEN Old ELSE last.slot)
\* Observe the entry appended in this transaction and the retained count.
Journal ==
    IF Op \in Actions /\ last.ok THEN
       /\ db.count = (IF Prior.count = 20 THEN 20 ELSE Prior.count + 1)
       /\ last.entry = <<V,Op,Old,db.slots[V],
            CASE Op = "Lookup" -> IF Old > 0 THEN "Found" ELSE "NotBooked"
              [] Op = "RequestInterpreter" -> "NeedsStaff"
              [] Op = "Cancel" -> "Cancelled"
              [] Op = "Book" -> "Booked"
              [] OTHER -> "Rescheduled">>
    ELSE last.entry = <<>>
Lifetime ==
    /\ (Op = "restart" => db = Prior)
    /\ (Op = "create" => db = Ready)
    /\ (Op = "drop" => db = Gone)
    /\ (Op = "start" /\ last.fault = "none" => last.ok = (Prior.mode = "ready"))
    /\ (Op = "start" /\ last.ok => db = Empty("active", db.rev))
    /\ (Op = "end" /\ last.fault = "none" =>
          last.ok = (Prior.mode = "active" /\ Prior.rev = last.revision))
    /\ (Op = "end" /\ last.ok => db = Ready)
Readback ==
    /\ (Op \in {"list","get"} /\ last.fault = "none" =>
          db = Prior /\ last.ok = (Op = "list" \/ Prior.mode = "active"))
    /\ (last.ok /\ Op = "list" => last.shown = {db.mode} \ {"absent"})
    /\ (last.ok /\ Op \in Actions \cup {"get","start"} => last.shown = {db})
    /\ (Op = "end" => last.shown = {})
============================================================================
