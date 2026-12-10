------------------------- MODULE CodeArtifactPackages -------------------------
EXTENDS Naturals
CONSTANT MaxRevision
VARIABLES status, body, rev, readName, served, prior, last
vars == <<status,body,rev,readName,served,prior,last>>
Names == {"a","b"}
Contents == {1,2}
Statuses == {"none","Unfinished","Published","Unlisted","Archived","Disposed"}
Targets == {"Published","Unlisted","Archived"}
Empty == [n \in Names |-> 0]
Snapshot == [status |-> status, body |-> body, rev |-> rev]
Downloadable == status \in {"Published","Unlisted"}

Init == /\ status="none" /\ body=Empty /\ rev=0 /\ readName="a" /\ served=0
        /\ prior=[status |-> "none", body |-> Empty, rev |-> 0] /\ last="none"

Frame(op) == /\ prior'=Snapshot /\ last'=op

\* One PublishPackageVersion call for asset n with content c. An identical
\* republish succeeds without change; a different content or a new asset on a
\* version that is no longer Unfinished is a conflict that changes nothing.
Publish(n,c,unfinished) ==
  LET fresh == status="none"
      add == body[n]=0 /\ (fresh \/ status="Unfinished")
      same == body[n]=c
      accepted == status # "Disposed" /\ (add \/ same)
      next == IF ~accepted THEN status
              ELSE IF status \in {"none","Unfinished"} THEN (IF unfinished THEN "Unfinished" ELSE "Published")
              ELSE status
      changed == accepted /\ (add \/ next # status)
  IN /\ rev < MaxRevision
     /\ status'=next
     /\ body'=IF accepted /\ add THEN [body EXCEPT ![n]=c] ELSE body
     /\ rev'=IF changed THEN rev+1 ELSE rev
     /\ UNCHANGED <<readName,served>>
     /\ Frame("publish")

Update(t) ==
  LET allowed == status \in {"Unfinished","Published","Unlisted","Archived"} /\ (status="Unfinished" => t="Published")
      changed == allowed /\ t # status
  IN /\ rev < MaxRevision
     /\ status'=IF changed THEN t ELSE status
     /\ rev'=IF changed THEN rev+1 ELSE rev
     /\ UNCHANGED <<body,readName,served>>
     /\ Frame("update")

Dispose ==
  LET allowed == status \notin {"none","Disposed"}
  IN /\ rev < MaxRevision
     /\ status'=IF allowed THEN "Disposed" ELSE status
     /\ body'=IF allowed THEN Empty ELSE body
     /\ rev'=IF allowed THEN rev+1 ELSE rev
     /\ UNCHANGED <<readName,served>>
     /\ Frame("dispose")

Delete ==
  /\ status'="none" /\ body'=Empty /\ rev'=0
  /\ UNCHANGED <<readName,served>>
  /\ Frame("delete")

Get(n) ==
  /\ readName'=n /\ served'=IF Downloadable THEN body[n] ELSE 0
  /\ UNCHANGED <<status,body,rev>>
  /\ Frame("get")

Next == \/ \E n \in Names, c \in Contents, u \in BOOLEAN : Publish(n,c,u)
        \/ \E t \in Targets : Update(t)
        \/ Dispose
        \/ Delete
        \/ \E n \in Names : Get(n)
        \/ UNCHANGED vars

TypeOK == /\ status \in Statuses /\ body \in [Names -> 0..2] /\ rev \in 0..MaxRevision
          /\ readName \in Names /\ served \in 0..2 /\ last \in {"none","publish","update","dispose","delete","get"}
\* A download returns exactly the stored bytes of a Published or Unlisted version, and nothing otherwise.
ServedExactlyStored == last="get" => served = IF Downloadable THEN body[readName] ELSE 0
\* An asset is added only while the version is absent or Unfinished, and a stored asset never changes.
PublishFrame == last="publish" =>
                  /\ (body # prior.body => prior.status \in {"none","Unfinished"})
                  /\ \A n \in Names : prior.body[n] # 0 => body[n]=prior.body[n]
\* A Disposed version holds no asset, and neither does an absent one.
DisposedHasNoAssets == status \in {"none","Disposed"} => body=Empty
\* A Disposed version never changes status except by deletion.
DisposedStays == (prior.status="Disposed" /\ last # "delete") => status="Disposed"
\* An Unfinished version can only become Published, and a version that left Unfinished never returns.
UnfinishedOnlyPublishes == (last="update" /\ prior.status="Unfinished") => status \in {"Unfinished","Published"}
NeverBackToUnfinished == (status="Unfinished" /\ last # "delete") => prior.status \in {"none","Unfinished"}
\* The revision changes exactly when the version does.
RevisionTracksChange == last \in {"publish","update","dispose"} =>
  IF status=prior.status /\ body=prior.body THEN rev=prior.rev ELSE rev=prior.rev+1
=============================================================================
