--------------------- MODULE BedrockFoundationCatalog ---------------------
EXTENDS Naturals

Teams == {"a", "b"}
Regions == {"east", "west"}
Local == {"local-one", "local-two"}
Aliases == Local \cup {"vendor", "profile"}
VARIABLES source, team, region, op, id, allowed, valid, done,
          readRegistry, evaluated, rows, fields, status, generations
vars == <<source, team, region, op, id, allowed, valid, done,
          readRegistry, evaluated, rows, fields, status, generations>>

Init ==
  /\ source \in {[a |-> {}, b |-> {"local-two","vendor"}],
                [a |-> {"local-one","profile"}, b |-> {}],
                [a |-> Local, b |-> Aliases]}
  /\ team \in Teams /\ region \in Regions
  /\ op \in {"list", "get"} /\ id \in Aliases
  /\ allowed \in BOOLEAN /\ valid \in BOOLEAN
  /\ done = FALSE /\ readRegistry = FALSE /\ evaluated = "none"
  /\ rows = {} /\ fields = {} /\ status = "none" /\ generations = 0

Target == IF op = "list" THEN <<"all","*">> ELSE <<region, id>>
Visible == source[team] \cap Local
Expected == IF ~valid \/ ~allowed THEN {}
            ELSE IF op = "list" THEN Visible ELSE Visible \cap {id}
Reply == IF ~valid THEN "invalid" ELSE IF ~allowed THEN "denied"
         ELSE IF op = "get" /\ Expected = {} THEN "missing" ELSE "ok"

Read ==
  /\ ~done /\ done' = TRUE
  /\ readRegistry' = (valid /\ allowed)
  /\ evaluated' = IF valid THEN Target ELSE "none"
  /\ rows' = Expected
  /\ fields' = IF Expected # {} THEN {"modelId","modelArn"} ELSE {}
  /\ status' = Reply
  /\ generations' = 0
  /\ UNCHANGED <<source, team, region, op, id, allowed, valid>>

Spec == Init /\ [][Read]_vars
AuthorityFirst == done => (readRegistry = (allowed /\ valid))
ActionResource == done => evaluated = (IF valid THEN Target ELSE "none")
LocalInventory == done => rows = Expected
IdentityFields == done => fields = (IF Expected # {} THEN {"modelId","modelArn"} ELSE {})
ReadOutcome == done => status = Reply
NoGeneration == generations = 0
=============================================================================
