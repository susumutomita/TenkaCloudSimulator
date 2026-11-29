----------------- MODULE GCPInterconnectLocationDirectory -----------------
EXTENDS Naturals
VARIABLES pending, reply, expected, data, linkScope, location, issued, epoch
vars == <<pending,reply,expected,data,linkScope,location,issued,epoch>>
Families == {"facility","remote"}
Actions == {"get","list","follow","next","order"}
Init == /\ pending = FALSE /\ reply = "none" /\ expected = "none"
        /\ data = "absent" /\ linkScope = 0 /\ location = "none"
        /\ issued = 0 /\ epoch = 1

Read(a,f,owner,project,known,query,tokenScope) ==
 LET can == owner /\ project /\ query /\ a # "order"
     nextOK == a # "next" \/ (issued = epoch /\ tokenScope)
     found == a \notin {"get","follow"} \/ known
     target == CASE a="follow" -> "facility" [] OTHER -> f
     accept == can /\ nextOK /\ found
     oracle == owner /\ project /\ query /\ a \in {"get","list","follow","next"}
                /\ (a # "next" \/ (issued = epoch /\ tokenScope))
                /\ (a \notin {"get","follow"} \/ known)
 IN /\ ~pending
    /\ pending' = TRUE
    /\ expected' = IF oracle THEN target ELSE "absent"
    /\ reply' = IF accept THEN target ELSE "absent"
    /\ data' = IF accept THEN "published" ELSE "absent"
    /\ linkScope' = IF accept THEN epoch ELSE 0
    /\ location' = IF accept /\ a="follow" THEN "paired" ELSE "none"
    /\ issued' = IF a="list" /\ accept THEN epoch ELSE issued
    /\ UNCHANGED epoch

Finish == /\ pending /\ pending' = FALSE /\ reply'="none" /\ expected'="none"
          /\ data'="absent" /\ linkScope'=0 /\ location'="none" /\ UNCHANGED <<issued,epoch>>
Restart == /\ ~pending /\ epoch=1 /\ epoch'=2 /\ issued'=0
           /\ UNCHANGED <<pending,reply,expected,data,linkScope,location>>
Next == (\E a \in Actions, f \in Families, owner,project,known,query,tokenScope \in BOOLEAN :
            Read(a,f,owner,project,known,query,tokenScope)) \/ Finish \/ Restart \/ UNCHANGED vars
TypeOK == /\ pending \in BOOLEAN /\ epoch \in 1..2 /\ issued \in 0..2
ReadAgreement == pending => reply=expected
PublishedOnly == pending => data = IF expected="absent" THEN "absent" ELSE "published"
ScopedLinks == pending => linkScope = IF expected="absent" THEN 0 ELSE epoch
KnownPair == location="paired" => (pending /\ reply="facility")
RestartDropsCursor == epoch=2 => issued # 1
=============================================================================
