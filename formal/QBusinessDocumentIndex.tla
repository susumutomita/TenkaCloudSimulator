------------------------- MODULE QBusinessDocumentIndex -------------------------
\* Amazon Q Business native indexes in two Regions: whole-batch ingestion,
\* deletion, the per-index document limit, cascade on index deletion and
\* retrieval that returns exactly the stored documents holding the query word.
EXTENDS Naturals, FiniteSets
CONSTANTS Regions, Ids, Words, Max
VARIABLES docs, live, prior, last, result
vars == <<docs, live, prior, last, result>>

None == "none"
Stored(r) == {id \in Ids : docs[r][id] # None}
Empty == [id \in Ids |-> None]
Op(k, r, allow, valid, over, b, w) ==
  [kind |-> k, r |-> r, allow |-> allow, valid |-> valid, wasLive |-> live[r], over |-> over, batch |-> b, word |-> w]
NoOp == [kind |-> "none", r |-> CHOOSE r \in Regions : TRUE, allow |-> FALSE, valid |-> FALSE, wasLive |-> FALSE, over |-> FALSE, batch |-> {}, word |-> None]
\* A refusal is decided by the recorded inputs, not by the action's own verdict.
Refused == ~last.allow \/ ~last.valid \/ ~last.wasLive \/ last.over

Init == /\ docs = [r \in Regions |-> Empty]
        /\ live = [r \in Regions |-> TRUE]
        /\ prior = docs
        /\ last = NoOp
        /\ result = {}

\* A batch is refused as a whole unless it is allowed, valid, aimed at a live
\* index and keeps the index within Max documents.
Put(r, batch, w, allow, valid) ==
  LET after == Stored(r) \cup batch
      ok == allow /\ valid /\ live[r] /\ Cardinality(after) <= Max
  IN /\ prior' = docs
     /\ docs' = IF ok THEN [docs EXCEPT ![r] = [id \in Ids |-> IF id \in batch THEN w ELSE docs[r][id]]] ELSE docs
     /\ last' = Op("put", r, allow, valid, Cardinality(after) > Max, batch, w)
     /\ UNCHANGED <<live, result>>

Remove(r, batch, allow) ==
  LET ok == allow /\ live[r]
  IN /\ prior' = docs
     /\ docs' = IF ok THEN [docs EXCEPT ![r] = [id \in Ids |-> IF id \in batch THEN None ELSE docs[r][id]]] ELSE docs
     /\ last' = Op("delete", r, allow, TRUE, FALSE, batch, None)
     /\ UNCHANGED <<live, result>>

DropIndex(r) ==
  /\ live[r]
  /\ prior' = docs
  /\ live' = [live EXCEPT ![r] = FALSE]
  /\ docs' = [docs EXCEPT ![r] = Empty]
  /\ last' = Op("dropIndex", r, TRUE, TRUE, FALSE, {}, None)
  /\ UNCHANGED result

MakeIndex(r) ==
  /\ ~live[r]
  /\ prior' = docs
  /\ live' = [live EXCEPT ![r] = TRUE]
  /\ last' = Op("makeIndex", r, TRUE, TRUE, FALSE, {}, None)
  /\ UNCHANGED <<docs, result>>

Search(r, w) ==
  /\ live[r]
  /\ prior' = docs
  /\ result' = {id \in Ids : docs[r][id] = w}
  /\ last' = Op("search", r, TRUE, TRUE, FALSE, {}, w)
  /\ UNCHANGED <<docs, live>>

Batches == SUBSET Ids \ {{}}
Next == \/ \E r \in Regions, b \in Batches, w \in Words, a, v \in BOOLEAN : Put(r, b, w, a, v)
        \/ \E r \in Regions, b \in Batches, a \in BOOLEAN : Remove(r, b, a)
        \/ \E r \in Regions : DropIndex(r) \/ MakeIndex(r)
        \/ \E r \in Regions, w \in Words : Search(r, w)

TypeOK == /\ docs \in [Regions -> [Ids -> Words \cup {None}]]
          /\ live \in [Regions -> BOOLEAN]
          /\ result \subseteq Ids
RefusedBatchFrame == (last.kind \in {"put", "delete"} /\ Refused) => docs = prior
WholeBatch == (last.kind = "put" /\ ~Refused) => \A id \in last.batch : docs[last.r][id] = last.word
RemovedBatch == (last.kind = "delete" /\ ~Refused) => last.batch \cap Stored(last.r) = {}
WithinLimit == \A r \in Regions : Cardinality(Stored(r)) <= Max
CascadeDelete == \A r \in Regions : ~live[r] => Stored(r) = {}
RegionIsolation == last.kind # "none" => \A r \in Regions \ {last.r} : docs[r] = prior[r]
SourceBacked == last.kind = "search" => result = {id \in Ids : docs[last.r][id] = last.word}
=============================================================================
