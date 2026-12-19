---------------------- MODULE ResilienceHubAppVersions ----------------------
EXTENDS Naturals, Sequences
CONSTANTS Templates, MaxPublished
VARIABLES app, draft, published, priorDraft, priorPublished, last
vars == <<app,draft,published,priorDraft,priorPublished,last>>
None == 0
Init == /\ app="absent" /\ draft=None /\ published = << >>
        /\ priorDraft=None /\ priorPublished = << >> /\ last="none"

Create == /\ app="absent" /\ app'="live" /\ last'="none"
          /\ priorDraft'=draft /\ priorPublished'=published
          /\ UNCHANGED <<draft,published>>

Put(t,allowed,valid) ==
  LET ok == app="live" /\ allowed /\ valid
  IN /\ priorDraft'=draft /\ priorPublished'=published
     /\ draft'=IF ok THEN t ELSE draft
     /\ published'=published
     /\ last'=IF app="live" /\ allowed /\ valid THEN "stored" ELSE "refused"
     /\ UNCHANGED app

Publish(allowed) ==
  LET ok == app="live" /\ allowed /\ draft # None /\ Len(published) < MaxPublished
  IN /\ priorDraft'=draft /\ priorPublished'=published
     /\ published'=IF ok THEN Append(published,draft) ELSE published
     /\ draft'=draft
     /\ last'=IF app="live" /\ allowed /\ draft # None /\ Len(published) < MaxPublished
              THEN "published" ELSE "refused"
     /\ UNCHANGED app

Delete == /\ app="live" /\ app'="absent" /\ last'="deleted"
          /\ draft'=None /\ published' = << >>
          /\ priorDraft'=None /\ priorPublished' = << >>

Next == Create \/ Delete
        \/ (\E t \in Templates, a,v \in BOOLEAN : Put(t,a,v))
        \/ (\E a \in BOOLEAN : Publish(a)) \/ UNCHANGED vars

TypeOK == /\ app \in {"absent","live"} /\ draft \in Templates \cup {None}
          /\ last \in {"none","stored","published","refused","deleted"}
          /\ \A i \in DOMAIN published : published[i] \in Templates \cup {None}
PublishedFromDraft == \A i \in DOMAIN published : published[i] # None
PublishedBound == Len(published) <= MaxPublished
RefusedWriteFrame == last="refused" => (draft=priorDraft /\ published=priorPublished)
DraftLeavesPublished == last="stored" => published=priorPublished
PublishCopiesDraft == last="published" =>
    (draft=priorDraft /\ published=Append(priorPublished,priorDraft))
NoVersionsWithoutApp == app="absent" => (draft=None /\ published = << >>)
=============================================================================
