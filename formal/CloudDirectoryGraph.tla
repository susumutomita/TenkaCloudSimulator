---- MODULE CloudDirectoryGraph ----
\* One Cloud Directory: its state, its objects and the named parent-child
\* links between them. Each request is authorized or denied first; a denied
\* or refused request changes nothing.
EXTENDS Naturals, FiniteSets

Root == "root"
Nodes == {"n1", "n2", "n3"}
Leaves == {"l"}
Objects == {Root} \cup Nodes \cup Leaves
Names == {"a"}
MaxDepth == 3
States == {"ENABLED", "DISABLED", "DELETED"}
Kinds == {"none", "create", "attach", "detach", "delete", "disable", "enable", "deletedir"}

VARIABLES dir, live, links, prev, last, refused, prevDir

vars == <<dir, live, links, prev, last, refused, prevDir>>
graph == <<dir, live, links>>

IsNode(o) == o \in Nodes \/ o = Root

Child(L, p, n) == {c \in Objects : <<p, n, c>> \in L}
Parents(L, c) == {l \in L : l[3] = c}

\* Reach(L, x, y): y is below x through one or more links.
Step(L, R) == R \cup {<<x, z>> \in Objects \X Objects : \E y \in Objects : <<x, y>> \in R /\ \E n \in Names : <<y, n, z>> \in L}
Edges(L) == {<<l[1], l[3]>> : l \in L}
Closure(L) == Step(L, Step(L, Step(L, Step(L, Edges(L)))))
Reach(L, x, y) == <<x, y>> \in Closure(L)

\* Links above an object and the longest chain below it, as the handlers
\* measure them on the links stored before the new one.
Chain(L, k, from, way) == \E o1, o2, o3 \in Objects :
    LET E == Edges(L)
        up(x, y) == IF way = "up" THEN <<y, x>> \in E ELSE <<x, y>> \in E
    IN \/ k = 1 /\ up(from, o1)
       \/ k = 2 /\ up(from, o1) /\ up(o1, o2)
       \/ k = 3 /\ up(from, o1) /\ up(o1, o2) /\ up(o2, o3)
Measure(L, o, way) == IF Chain(L, 3, o, way) THEN 3 ELSE IF Chain(L, 2, o, way) THEN 2 ELSE IF Chain(L, 1, o, way) THEN 1 ELSE 0

\* A chain of MaxDepth+1 links.
TooDeep(L) == \E o \in Objects : (\E y \in Objects : <<y, o>> \in Edges(L)) /\ Chain(L, 3, o, "down")

Init ==
    /\ dir = "ENABLED"
    /\ live = {Root}
    /\ links = {}
    /\ prev = <<"ENABLED", {Root}, {}>>
    /\ last = "none"
    /\ refused = FALSE
    /\ prevDir = "ENABLED"

\* Apply a request: denied or refused requests change nothing.
Answer(kind, allowed, ok, d2, live2, links2) ==
    /\ prev' = graph
    /\ prevDir' = dir
    /\ last' = kind
    /\ refused' = ~(allowed /\ ok)
    /\ IF allowed /\ ok
          THEN /\ dir' = d2 /\ live' = live2 /\ links' = links2
          ELSE UNCHANGED graph

\* AttachOK: the guards of AttachObject and of CreateObject with a parent.
AttachOK(p, c, n, L, alive) ==
    /\ dir = "ENABLED"
    /\ p \in alive /\ c \in alive
    /\ IsNode(p)
    /\ c # Root
    /\ (IsNode(c) => Parents(L, c) = {})
    /\ (IsNode(c) => ~(c = p \/ Reach(L, c, p)))
    /\ Child(L, p, n) = {}
    /\ Measure(L, p, "up") + 1 + Measure(L, c, "down") <= MaxDepth

Create(allowed, o) ==
    /\ o \notin live /\ o # Root
    /\ Answer("create", allowed, dir = "ENABLED", dir, live \cup {o}, links)

CreateAttached(allowed, o, p, n) ==
    /\ o \notin live /\ o # Root
    /\ Answer("create", allowed, AttachOK(p, o, n, links, live \cup {o}),
              dir, live \cup {o}, links \cup {<<p, n, o>>})

Attach(allowed, p, c, n) ==
    /\ Answer("attach", allowed, AttachOK(p, c, n, links, live), dir, live, links \cup {<<p, n, c>>})

Detach(allowed, p, n) ==
    /\ Answer("detach", allowed, dir = "ENABLED" /\ IsNode(p) /\ Child(links, p, n) # {},
              dir, live, {l \in links : ~(l[1] = p /\ l[2] = n)})

Delete(allowed, o) ==
    /\ Answer("delete", allowed,
              dir = "ENABLED" /\ o \in live /\ o # Root /\ \A l \in links : l[1] # o /\ l[3] # o,
              dir, live \ {o}, links)

Disable(allowed) == Answer("disable", allowed, dir # "DELETED", "DISABLED", live, links)
Enable(allowed) == Answer("enable", allowed, dir # "DELETED", "ENABLED", live, links)
DeleteDir(allowed) == Answer("deletedir", allowed, dir = "DISABLED", "DELETED", {}, {})

Next ==
    \E allowed \in BOOLEAN :
        \/ \E o \in Objects : Create(allowed, o) \/ Delete(allowed, o)
        \/ \E o \in Objects, p \in Objects, n \in Names : CreateAttached(allowed, o, p, n)
        \/ \E p, c \in Objects, n \in Names : Attach(allowed, p, c, n)
        \/ \E p \in Objects, n \in Names : Detach(allowed, p, n)
        \/ Disable(allowed) \/ Enable(allowed) \/ DeleteDir(allowed)

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ dir \in States
    /\ live \subseteq Objects
    /\ links \subseteq Objects \X Names \X Objects
    /\ last \in Kinds
    /\ refused \in BOOLEAN
    /\ prevDir \in States

NodeHasOneParent == \A c \in Nodes : Cardinality(Parents(links, c)) <= 1
LeafHasNoChildren == \A l \in links : IsNode(l[1])
RootHasNoParent == Parents(links, Root) = {}
NoCycle == LET C == Closure(links) IN \A o \in Objects : <<o, o>> \notin C
LinkNamesUnique == \A p \in Objects, n \in Names : Cardinality(Child(links, p, n)) <= 1
LinksJoinLiveObjects == \A l \in links : l[1] \in live /\ l[3] \in live
DepthBounded == ~TooDeep(links)
\* The graph changes only while the directory is enabled, except that
\* deleting a directory empties it.
WritesOnlyWhenEnabled == (<<prev[2], prev[3]>> # <<live, links>>) => (prevDir = "ENABLED" \/ last = "deletedir")
DeleteNeedsDisabled == (last = "deletedir" /\ ~refused) => prevDir = "DISABLED"
DeletedDirectoryIsEmpty == dir = "DELETED" => live = {} /\ links = {}
RefusedRequestChangesNothing == refused => graph = prev
====
