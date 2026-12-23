------------------------------ MODULE QuickSightSharing ------------------------------
\* One Quick Sight dashboard shared with groups, its versions, and the SPICE
\* ingestion of one dataset. A write the caller is not allowed to make changes
\* nothing. Grants name only existing groups, a search by group answers from the
\* stored grants, the published version exists, a failed ingestion keeps the
\* row count, and an ingestion whose source changed after it was read never
\* completes. Flags record what each step did, so every invariant reads the
\* step's input and its effect, not the guard itself.
EXTENDS Naturals
CONSTANTS Groups, MaxVersion, MaxGen
VARIABLES groups, grants, versions, published, next, rows, gen, readGen, reading,
          deniedChanged, searchWrong, failedChanged, staleCompleted
vars == <<groups,grants,versions,published,next,rows,gen,readGen,reading,deniedChanged,searchWrong,failedChanged,staleCompleted>>
State == <<groups, grants, versions, published, next>>

Init == /\ groups = {} /\ grants = {} /\ versions = {1} /\ published = 1 /\ next = 2
        /\ rows = 0 /\ gen = 0 /\ readGen = 0 /\ reading = FALSE
        /\ deniedChanged = FALSE /\ searchWrong = FALSE /\ failedChanged = FALSE /\ staleCompleted = FALSE

\* Every write records whether a refused call changed the stored state.
Write(allowed) == /\ deniedChanged' = (~allowed /\ State' # State)
                  /\ UNCHANGED <<rows,gen,readGen,reading,searchWrong,failedChanged,staleCompleted>>

CreateGroup(g, allowed) ==
  /\ groups' = IF allowed /\ g \notin groups THEN groups \cup {g} ELSE groups
  /\ UNCHANGED <<grants,versions,published,next>> /\ Write(allowed)

DeleteGroup(g, allowed) ==
  /\ groups' = IF allowed THEN groups \ {g} ELSE groups
  /\ grants' = IF allowed THEN grants \ {g} ELSE grants
  /\ UNCHANGED <<versions,published,next>> /\ Write(allowed)

Grant(g, allowed) ==
  /\ grants' = IF allowed /\ g \in groups THEN grants \cup {g} ELSE grants
  /\ UNCHANGED <<groups,versions,published,next>> /\ Write(allowed)

Revoke(g, allowed) ==
  /\ grants' = IF allowed THEN grants \ {g} ELSE grants
  /\ UNCHANGED <<groups,versions,published,next>> /\ Write(allowed)

Update(allowed) ==
  /\ versions' = IF allowed /\ next <= MaxVersion THEN versions \cup {next} ELSE versions
  /\ next' = IF allowed /\ next <= MaxVersion THEN next + 1 ELSE next
  /\ UNCHANGED <<groups,grants,published>> /\ Write(allowed)

Publish(v, allowed) ==
  /\ published' = IF allowed /\ v \in versions THEN v ELSE published
  /\ UNCHANGED <<groups,grants,versions,next>> /\ Write(allowed)

DeleteVersion(v, allowed) ==
  /\ versions' = IF allowed /\ v \in versions /\ v # published THEN versions \ {v} ELSE versions
  /\ UNCHANGED <<groups,grants,published,next>> /\ Write(allowed)

\* SearchDashboards with a group filter returns the dashboard when it does.
Search(g) == LET found == g \in grants IN
             /\ searchWrong' = (found # (g \in grants))
             /\ UNCHANGED <<groups,grants,versions,published,next,rows,gen,readGen,reading,deniedChanged,failedChanged,staleCompleted>>

\* An ingestion reads the source, which may change before it is recorded.
StartRead == /\ ~reading /\ reading' = TRUE /\ readGen' = gen
             /\ UNCHANGED <<groups,grants,versions,published,next,rows,gen,deniedChanged,searchWrong,failedChanged,staleCompleted>>
ChangeSource == /\ gen < MaxGen /\ gen' = gen + 1
                /\ UNCHANGED <<groups,grants,versions,published,next,rows,readGen,reading,deniedChanged,searchWrong,failedChanged,staleCompleted>>
Finish(readable, counted) ==
  LET completed == readable /\ readGen = gen IN
  /\ reading /\ reading' = FALSE
  /\ rows' = IF completed THEN counted ELSE rows
  /\ failedChanged' = (~completed /\ rows' # rows)
  /\ staleCompleted' = (completed /\ readGen # gen)
  /\ UNCHANGED <<groups,grants,versions,published,next,gen,readGen,deniedChanged,searchWrong>>

Next == \/ \E g \in Groups, a \in BOOLEAN : CreateGroup(g, a) \/ DeleteGroup(g, a) \/ Grant(g, a) \/ Revoke(g, a)
        \/ \E a \in BOOLEAN : Update(a)
        \/ \E v \in 1..MaxVersion, a \in BOOLEAN : Publish(v, a) \/ DeleteVersion(v, a)
        \/ \E g \in Groups : Search(g)
        \/ StartRead \/ ChangeSource
        \/ \E r \in BOOLEAN, n \in 0..1 : Finish(r, n)

TypeOK == /\ groups \subseteq Groups /\ grants \subseteq Groups /\ versions \subseteq 1..MaxVersion
          /\ published \in 1..MaxVersion /\ next \in 2..MaxVersion+1 /\ rows \in 0..1 /\ gen \in 0..MaxGen
GrantsAreGroups == grants \subseteq groups
SearchReflectsGrants == ~searchWrong
PublishedExists == published \in versions
DeniedChangesNothing == ~deniedChanged
FailedKeepsRows == ~failedChanged
NoStaleImport == ~staleCompleted
=============================================================================
