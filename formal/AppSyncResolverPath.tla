------------------------- MODULE AppSyncResolverPath -------------------------
EXTENDS Naturals
CONSTANT APIs
VARIABLES st, prior, permit, op, target
vars == <<st, prior, permit, op, target>>
Blank == [alive |-> FALSE, schema |-> "none", status |-> "NOT_APPLICABLE", src |-> "absent", res |-> "none"]
Decisions == {"allow", "deny", "implicit"}
Init == /\ st = [a \in APIs |-> Blank] /\ prior = st /\ permit = TRUE /\ op = "none" /\ target \in APIs

\* One request against API a. A refused request (denied, storage failure or a
\* guard that does not hold) leaves every API as it was.
Step(a, kind, next, guard, d, s) ==
  LET ok == d="allow" /\ s /\ guard
  IN /\ st' = IF ok THEN next ELSE st
     /\ prior' = st /\ permit' = (d = "allow" /\ s) /\ op' = kind /\ target' = a

CreateApi(a, d, s) == Step(a, "createApi", [st EXCEPT ![a] = [Blank EXCEPT !.alive = TRUE]], ~st[a].alive, d, s)
DeleteApi(a, d, s) == Step(a, "deleteApi", [st EXCEPT ![a] = Blank], st[a].alive, d, s)
StartSchema(a, doc, d, s) ==
  LET cur == st[a]
      failed == doc="invalid" \/ (doc="withoutF" /\ cur.res # "none")
      after == IF failed THEN [cur EXCEPT !.status="FAILED"] ELSE [cur EXCEPT !.schema=doc, !.status="SUCCESS"]
  IN Step(a, "schema", [st EXCEPT ![a] = after], cur.alive, d, s)
PutDataSource(a, type, d, s) ==
  Step(a, "source", [st EXCEPT ![a].src = type], st[a].alive /\ ~(st[a].res="vtlBare" /\ type # "LAMBDA"), d, s)
DeleteDataSource(a, d, s) ==
  Step(a, "dropSource", [st EXCEPT ![a].src = "absent"], st[a].alive /\ st[a].src # "absent" /\ st[a].res = "none", d, s)
PutResolver(a, form, create, d, s) ==
  Step(a, "resolver", [st EXCEPT ![a].res = form],
       st[a].alive /\ st[a].schema="withF" /\ st[a].src # "absent" /\ ~(form="vtlBare" /\ st[a].src # "LAMBDA")
         /\ (create <=> st[a].res = "none"), d, s)
DeleteResolver(a, d, s) == Step(a, "dropResolver", [st EXCEPT ![a].res = "none"], st[a].res # "none", d, s)

Next == \E a \in APIs, d \in Decisions, s \in BOOLEAN :
          \/ CreateApi(a, d, s) \/ DeleteApi(a, d, s) \/ DeleteDataSource(a, d, s) \/ DeleteResolver(a, d, s)
          \/ \E doc \in {"withF", "withoutF", "invalid"} : StartSchema(a, doc, d, s)
          \/ \E type \in {"LAMBDA", "NONE"} : PutDataSource(a, type, d, s)
          \/ \E form \in {"vtlFull", "vtlBare", "code"}, create \in BOOLEAN : PutResolver(a, form, create, d, s)

TypeOK == /\ permit \in BOOLEAN /\ target \in APIs
          /\ \A a \in APIs : /\ st[a].alive \in BOOLEAN
                             /\ st[a].schema \in {"none", "withF", "withoutF"}
                             /\ st[a].status \in {"NOT_APPLICABLE", "SUCCESS", "FAILED"}
                             /\ st[a].src \in {"absent", "LAMBDA", "NONE"}
                             /\ st[a].res \in {"none", "vtlFull", "vtlBare", "code"}
ResolverOnSchemaField == \A a \in APIs : st[a].res # "none" => (st[a].alive /\ st[a].schema = "withF")
ResolverHasDataSource == \A a \in APIs : st[a].res # "none" => st[a].src # "absent"
TemplatesWhereRequired == \A a \in APIs : st[a].res = "vtlBare" => st[a].src = "LAMBDA"
StatusMatchesSchema == \A a \in APIs : /\ st[a].status = "SUCCESS" => st[a].schema # "none"
                                       /\ st[a].status = "NOT_APPLICABLE" => st[a].schema = "none"
NoStateWithoutAPI == \A a \in APIs : ~st[a].alive => st[a] = Blank
FailedSchemaKeepsDefinition ==
  (permit /\ op = "schema" /\ st[target].status = "FAILED") => st[target].schema = prior[target].schema
FailedWriteFrame == ~permit => st = prior
ApiIsolation == \A b \in APIs : b # target => st[b] = prior[b]
=============================================================================
