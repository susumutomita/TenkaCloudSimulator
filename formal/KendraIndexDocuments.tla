---- MODULE KendraIndexDocuments ----
\* Amazon Kendra documents in the simulator: BatchPutDocument, BatchDeleteDocument,
\* DeleteIndex and Query on two indexes (standing for this index and any other
\* index, Region or team). Text matching is abstracted to equality of one word.
EXTENDS Naturals, FiniteSets

Indexes == {"i1", "i2"}
Docs == {"d1", "d2"}
Words == {"w1", "w2"}
None == "none"
MaxDocs == 1

VARIABLES exists, stored, prev, last, answer

vars == <<exists, stored, prev, last, answer>>

Count(i) == Cardinality({d \in Docs : stored[i][d] # None})
Empty == [d \in Docs |-> None]

TypeOK ==
  /\ exists \in [Indexes -> BOOLEAN]
  /\ stored \in [Indexes -> [Docs -> Words \cup {None}]]
  /\ prev \in [Indexes -> [Docs -> Words \cup {None}]]
  /\ last \in [op : {"init", "create", "put", "delete", "dropindex", "query"}, idx : Indexes,
               word : Words \cup {None}, allowed : BOOLEAN, valid : BOOLEAN]
  /\ answer \in SUBSET Docs

Init ==
  /\ exists = [i \in Indexes |-> FALSE]
  /\ stored = [i \in Indexes |-> Empty]
  /\ prev = stored
  /\ last = [op |-> "init", idx |-> "i1", word |-> None, allowed |-> TRUE, valid |-> TRUE]
  /\ answer = {}

Create(i) ==
  /\ ~exists[i]
  /\ exists' = [exists EXCEPT ![i] = TRUE]
  /\ stored' = [stored EXCEPT ![i] = Empty]
  /\ prev' = stored
  /\ last' = [op |-> "create", idx |-> i, word |-> None, allowed |-> TRUE, valid |-> TRUE]
  /\ answer' = {}

\* A batch is stored only when authorized, valid, for an existing index and
\* within the quota counted inside the write; otherwise nothing changes.
Put(i, d, w, allowed, valid) ==
  LET after == [stored[i] EXCEPT ![d] = w]
      fits == Cardinality({x \in Docs : after[x] # None}) <= MaxDocs
  IN /\ stored' = IF allowed /\ valid /\ exists[i] /\ fits
                    THEN [stored EXCEPT ![i] = after] ELSE stored
     /\ prev' = stored
     /\ last' = [op |-> "put", idx |-> i, word |-> w, allowed |-> allowed, valid |-> valid]
     /\ answer' = {}
     /\ UNCHANGED exists

Delete(i, d, allowed) ==
  /\ stored' = IF allowed /\ exists[i] THEN [stored EXCEPT ![i][d] = None] ELSE stored
  /\ prev' = stored
  /\ last' = [op |-> "delete", idx |-> i, word |-> None, allowed |-> allowed, valid |-> TRUE]
  /\ answer' = {}
  /\ UNCHANGED exists

\* Deleting an index removes its documents with it.
DropIndex(i, allowed) ==
  /\ exists' = IF allowed THEN [exists EXCEPT ![i] = FALSE] ELSE exists
  /\ stored' = IF allowed THEN [stored EXCEPT ![i] = Empty] ELSE stored
  /\ prev' = stored
  /\ last' = [op |-> "dropindex", idx |-> i, word |-> None, allowed |-> allowed, valid |-> TRUE]
  /\ answer' = {}

\* A query is authorized on its index before anything is read and answers
\* exactly the stored documents of that index that contain the word.
Query(i, w, allowed) ==
  /\ answer' = IF allowed /\ exists[i] THEN {d \in Docs : stored[i][d] = w} ELSE {}
  /\ prev' = stored
  /\ last' = [op |-> "query", idx |-> i, word |-> w, allowed |-> allowed, valid |-> TRUE]
  /\ UNCHANGED <<exists, stored>>

Next ==
  \/ \E i \in Indexes : Create(i)
  \/ \E i \in Indexes, d \in Docs, w \in Words, a \in BOOLEAN, v \in BOOLEAN : Put(i, d, w, a, v)
  \/ \E i \in Indexes, d \in Docs, a \in BOOLEAN : Delete(i, d, a)
  \/ \E i \in Indexes, a \in BOOLEAN : DropIndex(i, a)
  \/ \E i \in Indexes, w \in Words, a \in BOOLEAN : Query(i, w, a)

QuotaBound == \A i \in Indexes : Count(i) <= MaxDocs

RefusedFrame == (~last.allowed \/ ~last.valid) => stored = prev /\ answer = {}

NoOrphanDocuments == \A i \in Indexes : ~exists[i] => stored[i] = Empty

IndexIsolation == last.op \in {"put", "delete", "dropindex"} =>
  \A j \in Indexes \ {last.idx} : stored[j] = prev[j]

QueryAnswersStored == (last.op = "query" /\ last.allowed) =>
  answer = {d \in Docs : prev[last.idx][d] = last.word}

====
