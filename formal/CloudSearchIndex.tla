------------------------------ MODULE CloudSearchIndex ------------------------------
EXTENDS Naturals
VARIABLES pend, dep, indexed, docs, cur, shown, last
vars == <<pend,dep,indexed,docs,cur,shown,last>>
Fields == {"title","plot"}
Docs == {"a","b"}
FieldOf(d) == IF d="a" THEN "title" ELSE "plot"
Gens == 1..2
Idle == [kind |-> "none", ok |-> TRUE, d |-> "a", gen |-> 1, auth |-> TRUE, prevDep |-> {}, before |-> {}]
Init == /\ pend={} /\ dep={} /\ indexed=FALSE /\ docs={} /\ cur=1 /\ shown={} /\ last=Idle

Define(f) == /\ pend'=pend \cup {f}
             /\ last'=[Idle EXCEPT !.kind="config", !.prevDep=dep]
             /\ UNCHANGED <<dep,indexed,docs,cur,shown>>
Remove(f) == /\ pend'=pend \ {f}
             /\ last'=[Idle EXCEPT !.kind="config", !.prevDep=dep]
             /\ UNCHANGED <<dep,indexed,docs,cur,shown>>
Index == /\ dep'=pend /\ indexed'=TRUE
         /\ last'=[Idle EXCEPT !.kind="index", !.prevDep=dep]
         /\ UNCHANGED <<pend,docs,cur,shown>>

Upload(d,gen,auth,valid,within) ==
  LET ok == auth /\ valid /\ within /\ gen=cur /\ indexed /\ FieldOf(d) \in dep
  IN /\ docs'=IF ok THEN docs \cup {d} ELSE docs
     /\ last'=[Idle EXCEPT !.kind="upload", !.ok=ok, !.d=d, !.gen=gen, !.auth=auth, !.before=docs]
     /\ UNCHANGED <<pend,dep,indexed,cur,shown>>
Remove1(d,gen,auth) ==
  LET ok == auth /\ gen=cur /\ indexed
  IN /\ docs'=IF ok THEN docs \ {d} ELSE docs
     /\ last'=[Idle EXCEPT !.kind="delete", !.ok=ok, !.d=d, !.gen=gen, !.auth=auth, !.before=docs]
     /\ UNCHANGED <<pend,dep,indexed,cur,shown>>
Search(gen,auth) ==
  LET ok == auth /\ gen=cur /\ indexed
  IN /\ shown'=IF ok THEN {d \in docs : FieldOf(d) \in dep} ELSE {}
     /\ last'=[Idle EXCEPT !.kind="search", !.ok=ok, !.gen=gen, !.auth=auth]
     /\ UNCHANGED <<pend,dep,indexed,docs,cur>>
Recreate == /\ cur < 2 /\ cur'=cur+1 /\ pend'={} /\ dep'={} /\ indexed'=FALSE /\ docs'={} /\ shown'={}
            /\ last'=[Idle EXCEPT !.kind="recreate"]

Next == (\E f \in Fields : Define(f) \/ Remove(f)) \/ Index
        \/ (\E d \in Docs, g \in Gens, a,v,w \in BOOLEAN : Upload(d,g,a,v,w))
        \/ (\E d \in Docs, g \in Gens, a \in BOOLEAN : Remove1(d,g,a))
        \/ (\E g \in Gens, a \in BOOLEAN : Search(g,a))
        \/ Recreate \/ UNCHANGED vars

TypeOK == /\ pend \subseteq Fields /\ dep \subseteq Fields /\ indexed \in BOOLEAN /\ docs \subseteq Docs
          /\ cur \in Gens /\ shown \subseteq Docs
DeployOnlyByIndex == last.kind="config" => dep=last.prevDep
RefusedUploadChangesNothing == (last.kind \in {"upload","delete"} /\ ~last.ok) => docs=last.before
AdmittedUpload == (last.kind="upload" /\ last.ok) =>
                    (last.auth /\ last.gen=cur /\ indexed /\ FieldOf(last.d) \in dep)
SearchSeesDeployedOnly == last.kind="search" => shown \subseteq {d \in docs : FieldOf(d) \in dep}
StaleEndpointRefused == (last.kind="search" /\ (last.gen # cur \/ ~last.auth)) => shown={}
RecreatedDomainEmpty == last.kind="recreate" => (docs={} /\ pend={} /\ dep={} /\ ~indexed)
=============================================================================
