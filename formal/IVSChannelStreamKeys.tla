------------------------- MODULE IVSChannelStreamKeys -------------------------
\* IVS channels and stream keys (issue #225). CreateChannel stores a channel
\* and its one stream key together; a channel holds at most one key; a
\* channel may name only an existing recording configuration; a referenced
\* recording configuration cannot be deleted; DeleteChannel removes the
\* channel with the keys it authorized and refuses if a key was replaced
\* meanwhile; no stream is ever live. Refused requests change nothing.
EXTENDS Naturals, FiniteSets
CONSTANTS Channels, Keys, MaxKeys
VARIABLES chan, key, rec, uses, authorized, live, phase, permit, prior, deletedForeign
vars == <<chan, key, rec, uses, authorized, live, phase, permit, prior, deletedForeign>>
State == <<chan, key, rec, uses>>
NoChannel == "none"

Init == /\ chan = [c \in Channels |-> FALSE] /\ key = [k \in Keys |-> NoChannel]
        /\ rec = TRUE /\ uses = [c \in Channels |-> FALSE] /\ authorized = [c \in Channels |-> {}]
        /\ live = FALSE /\ phase = "idle" /\ permit = TRUE
        /\ prior = <<[c \in Channels |-> FALSE], [k \in Keys |-> NoChannel], TRUE, [c \in Channels |-> FALSE]>>
        /\ deletedForeign = FALSE

KeysOf(c) == {k \in Keys : key[k] = c}
Done(ok, decided) == phase' = "done" /\ prior' = State /\ permit' = decided

CreateChannel(c, k, allowed, withRec) ==
  /\ ~chan[c] /\ key[k] = NoChannel
  /\ LET permitted == (rec \/ ~withRec) /\ allowed
         ok == allowed /\ (rec \/ ~withRec) IN
     /\ Done(ok, permitted)
     /\ chan' = IF ok THEN [chan EXCEPT ![c] = TRUE] ELSE chan
     /\ key' = IF ok THEN [key EXCEPT ![k] = c] ELSE key
     /\ uses' = IF ok THEN [uses EXCEPT ![c] = withRec] ELSE uses
  /\ UNCHANGED <<rec, authorized, live, deletedForeign>>

CreateStreamKey(c, k, allowed) ==
  /\ chan[c] /\ key[k] = NoChannel
  /\ LET permitted == Cardinality(KeysOf(c)) < MaxKeys /\ allowed
         ok == allowed /\ Cardinality(KeysOf(c)) < MaxKeys IN
     /\ Done(ok, permitted)
     /\ key' = IF ok THEN [key EXCEPT ![k] = c] ELSE key
  /\ UNCHANGED <<chan, rec, uses, authorized, live, deletedForeign>>

DeleteStreamKey(k) ==
  /\ key[k] # NoChannel
  /\ Done(TRUE, TRUE) /\ key' = [key EXCEPT ![k] = NoChannel]
  /\ UNCHANGED <<chan, rec, uses, authorized, live, deletedForeign>>

\* DeleteChannel authorizes the keys it read, then commits separately.
AuthorizeDelete(c) ==
  /\ chan[c] /\ authorized' = [authorized EXCEPT ![c] = KeysOf(c)] /\ phase' = "idle"
  /\ UNCHANGED <<chan, key, rec, uses, live, permit, prior, deletedForeign>>

CommitDelete(c) ==
  /\ chan[c]
  /\ LET ok == KeysOf(c) \subseteq authorized[c] IN
     /\ Done(ok, ok)
     /\ chan' = IF ok THEN [chan EXCEPT ![c] = FALSE] ELSE chan
     /\ key' = IF ok THEN [k \in Keys |-> IF key[k] = c THEN NoChannel ELSE key[k]] ELSE key
     /\ uses' = IF ok THEN [uses EXCEPT ![c] = FALSE] ELSE uses
     /\ deletedForeign' = (deletedForeign \/ (ok /\ ~(KeysOf(c) \subseteq authorized[c])))
  /\ UNCHANGED <<rec, authorized, live>>

DeleteRecording ==
  /\ rec
  /\ LET permitted == \A c \in Channels : ~uses[c]
         ok == \A c \in Channels : ~uses[c] IN
     /\ Done(ok, permitted) /\ rec' = IF ok THEN FALSE ELSE rec
  /\ UNCHANGED <<chan, key, uses, authorized, live, deletedForeign>>

\* GetStream, StopStream and PutMetadata: no ingest server, so never live.
StreamOperation == /\ live' = FALSE /\ phase' = "idle"
                   /\ UNCHANGED <<chan, key, rec, uses, authorized, permit, prior, deletedForeign>>

Next == \/ \E c \in Channels, k \in Keys, a, r \in BOOLEAN : CreateChannel(c, k, a, r)
        \/ \E c \in Channels, k \in Keys, a \in BOOLEAN : CreateStreamKey(c, k, a)
        \/ \E k \in Keys : DeleteStreamKey(k)
        \/ \E c \in Channels : AuthorizeDelete(c) \/ CommitDelete(c)
        \/ DeleteRecording \/ StreamOperation

TypeOK == /\ chan \in [Channels -> BOOLEAN] /\ rec \in BOOLEAN /\ permit \in BOOLEAN
          /\ key \in [Keys -> Channels \cup {NoChannel}]
KeysBelongToChannels == \A k \in Keys : key[k] # NoChannel => chan[key[k]]
OneKeyPerChannel == \A c \in Channels : Cardinality(KeysOf(c)) <= MaxKeys
ReferencedRecordingExists == \A c \in Channels : uses[c] => rec
RefusalChangesNothing == (phase = "done" /\ ~permit) => State = prior
OnlyAuthorizedKeysDeleted == ~deletedForeign
NeverLive == ~live
=============================================================================
