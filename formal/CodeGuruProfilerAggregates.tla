---------------------- MODULE CodeGuruProfilerAggregates ----------------------
EXTENDS Naturals
\* Two Regions hold a profiling group of the same name. Agents post profiles
\* into five-minute buckets, a profile token deduplicates a retried post, and
\* reads sum only the aggregates whose documented retention has not passed.
Regions == {"east", "tokyo"}
Buckets == {0, 1}
Decisions == {"allow", "deny", "implicit"}
Max == 2
VARIABLES exists, agg, tok, tokPosts, now, op, region, permit, before, shown
vars == <<exists, agg, tok, tokPosts, now, op, region, permit, before, shown>>
Zero == [b \in Buckets |-> 0]
State == <<exists, agg, tok>>
BucketAt(t) == IF t < 2 THEN 0 ELSE 1
\* The specification of retention: bucket b is readable while now < 2*b + 2.
Kept(b, t) == t < 2 * b + 2
Visible(r) == (IF Kept(0, now) THEN agg[r][0] ELSE 0) + (IF Kept(1, now) THEN agg[r][1] ELSE 0)

Init == /\ exists = [r \in Regions |-> FALSE] /\ agg = [r \in Regions |-> Zero]
        /\ tok = [r \in Regions |-> FALSE] /\ tokPosts = [r \in Regions |-> 0]
        /\ now = 0 /\ op = "none" /\ region = "east" /\ permit = FALSE
        /\ before = <<exists, agg, tok>> /\ shown = 0

Create(r) == /\ ~exists[r] /\ exists' = [exists EXCEPT ![r] = TRUE]
             /\ op' = "create" /\ region' = r /\ permit' = TRUE /\ before' = State
             /\ UNCHANGED <<agg, tok, tokPosts, now, shown>>

Delete(r) == /\ exists[r] /\ exists' = [exists EXCEPT ![r] = FALSE]
             /\ agg' = [agg EXCEPT ![r] = Zero]
             /\ tok' = [tok EXCEPT ![r] = FALSE] /\ tokPosts' = [tokPosts EXCEPT ![r] = 0]
             /\ op' = "delete" /\ region' = r /\ permit' = TRUE /\ before' = State
             /\ UNCHANGED <<now, shown>>

Post(r, withToken, decision, valid) ==
  LET ok == decision = "allow" /\ valid /\ exists[r] /\ agg[r][BucketAt(now)] < Max
      dup == withToken /\ tok[r]
      write == ok /\ ~dup
      b == BucketAt(now)
  IN /\ agg' = IF write THEN [agg EXCEPT ![r][b] = @ + 1] ELSE agg
     /\ tok' = IF write /\ withToken THEN [tok EXCEPT ![r] = TRUE] ELSE tok
     /\ tokPosts' = IF write /\ withToken THEN [tokPosts EXCEPT ![r] = @ + 1] ELSE tokPosts
     /\ op' = "post" /\ region' = r /\ before' = State
     /\ permit' = (decision = "allow" /\ valid /\ exists[r] /\ agg[r][BucketAt(now)] < Max)
     /\ UNCHANGED <<exists, now, shown>>

Read(r, decision) ==
  /\ shown' = IF decision = "allow" /\ exists[r]
                THEN (IF now < 2 THEN agg[r][0] ELSE 0) + (IF now < 4 THEN agg[r][1] ELSE 0)
                ELSE Max * 3
  /\ op' = "read" /\ region' = r /\ permit' = (decision = "allow" /\ exists[r]) /\ before' = State
  /\ UNCHANGED <<exists, agg, tok, tokPosts, now>>

ExpireToken(r) == /\ tok[r] /\ tok' = [tok EXCEPT ![r] = FALSE] /\ tokPosts' = [tokPosts EXCEPT ![r] = 0]
                  /\ op' = "expire" /\ region' = r /\ permit' = TRUE /\ before' = State
                  /\ UNCHANGED <<exists, agg, now, shown>>

Tick == /\ now < 4 /\ now' = now + 1 /\ op' = "tick" /\ before' = State
        /\ UNCHANGED <<exists, agg, tok, tokPosts, region, permit, shown>>

Next == \/ \E r \in Regions : Create(r) \/ Delete(r) \/ ExpireToken(r)
        \/ \E r \in Regions, k \in BOOLEAN, d \in Decisions, v \in BOOLEAN : Post(r, k, d, v)
        \/ \E r \in Regions, d \in Decisions : Read(r, d)
        \/ Tick

TypeOK == /\ exists \in [Regions -> BOOLEAN] /\ tok \in [Regions -> BOOLEAN]
          /\ agg \in [Regions -> [Buckets -> 0..Max]] /\ tokPosts \in [Regions -> 0..Max]
          /\ now \in 0..4 /\ permit \in BOOLEAN
RefusedPostFrame == (op = "post" /\ ~permit) => State = before
TokenOnce == \A r \in Regions : tokPosts[r] <= 1
DeleteCascade == \A r \in Regions : ~exists[r] => (agg[r] = Zero /\ ~tok[r] /\ tokPosts[r] = 0)
PeerFrame == (op = "post") => \A s \in Regions \ {region} : agg[s] = before[2][s] /\ tok[s] = before[3][s]
RetainedRead == (op = "read" /\ permit) => shown = Visible(region)
DeniedRead == (op = "read" /\ ~permit) => shown = Max * 3
=============================================================================
