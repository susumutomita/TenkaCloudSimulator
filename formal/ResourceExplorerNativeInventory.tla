---------------------- MODULE ResourceExplorerNativeInventory ----------------------
EXTENDS Naturals, FiniteSets
\* Search pages over catalog rows (creation order) followed by resources of
\* native stores (ARN order), read at the instant of each page. The search runs
\* in Region a. c1 is a catalog row in a; n1 a native resource in a, n2 one in
\* b and ng a global native resource (IAM). A LOCAL index covers a and global
\* resources; an AGGREGATOR also covers b. A token is the position of the last
\* returned resource: a catalog sequence number or a native ARN, both stable.
Catalog == {"c1"}
Native == {"n1","n2","ng"}
Resources == Catalog \cup Native
Reg(r) == IF r = "n2" THEN "b" ELSE IF r = "ng" THEN "g" ELSE "a"
Pos(r) == IF r = "c1" THEN 1 ELSE IF r = "n1" THEN 2 ELSE IF r = "n2" THEN 3 ELSE 4
VARIABLES exists, agg, cur, seen, stayed, dup, done, out, snap
vars == <<exists,agg,cur,seen,stayed,dup,done,out,snap>>

\* The specification of what the index covers.
InIndex(e, a) == {r \in e : Reg(r) \in {"a","g"} \/ (a /\ Reg(r) = "b")}
\* What the implementation answers from.
Answerable(e, a) == {r \in e : Reg(r) \in {"a","g"} \/ (a /\ Reg(r) = "b")}
After(c) == {r \in Answerable(exists, agg) : Pos(r) > c}
Min(S) == CHOOSE r \in S : \A s \in S : Pos(r) <= Pos(s)

Init == /\ exists = {} /\ agg \in BOOLEAN /\ cur = 0 /\ seen = {} /\ stayed = {}
        /\ dup = FALSE /\ done = FALSE /\ out = "none" /\ snap = {}

Create(r) == /\ r \notin exists /\ exists' = exists \cup {r}
             /\ UNCHANGED <<agg,cur,seen,stayed,dup,done,out,snap>>
Delete(r) == /\ r \in exists /\ exists' = exists \ {r} /\ stayed' = stayed \ {r}
             /\ UNCHANGED <<agg,cur,seen,dup,done,out,snap>>
\* A first page: no token.
Start == /\ cur' = 0 /\ seen' = {} /\ stayed' = InIndex(exists, agg) /\ dup' = FALSE
         /\ done' = FALSE /\ out' = "none" /\ snap' = {}
         /\ UNCHANGED <<exists,agg>>
\* One page of one resource, continuing after the token.
Page == /\ ~done
        /\ IF After(cur) = {}
           THEN /\ done' = TRUE /\ out' = "none" /\ snap' = exists
                /\ UNCHANGED <<cur,seen,dup>>
           ELSE LET nxt == Min(After(cur)) IN
                /\ cur' = Pos(nxt) /\ seen' = seen \cup {nxt} /\ dup' = (dup \/ nxt \in seen)
                /\ out' = nxt /\ snap' = exists /\ UNCHANGED done
        /\ UNCHANGED <<exists,agg,stayed>>

Next == \/ \E r \in Resources : Create(r) \/ Delete(r)
        \/ Start \/ Page

TypeOK == /\ exists \subseteq Resources /\ agg \in BOOLEAN /\ cur \in 0..4 /\ seen \subseteq Resources
          /\ stayed \subseteq Resources /\ dup \in BOOLEAN /\ done \in BOOLEAN /\ out \in Resources \cup {"none"}
\* Every answer is a resource that existed in a store at the instant of the page.
Stored == out # "none" => out \in snap
\* A local index reports only its own Region and global resources, for native
\* resources as for catalog rows.
RegionIsolation == \A r \in seen : Reg(r) \in {"a","g"} \/ agg
\* No resource is reported twice while paging, across the catalog and native parts.
NoRepeat == ~dup
\* Every resource of either kind the index covered when the search started and
\* that still exists has been reported when the last page ends.
NoGap == done => stayed \subseteq seen
====
