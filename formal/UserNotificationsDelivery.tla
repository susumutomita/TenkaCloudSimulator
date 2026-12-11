---------------------- MODULE UserNotificationsDelivery ----------------------
\* AWS User Notifications in the simulator: event rules of notification
\* configurations match actual CodeCommit changes, notifications are stored in
\* the Region of the change, read per Region within the retention period and
\* removed with their configuration; refused writes change nothing.
EXTENDS Naturals, FiniteSets
VARIABLES live, agg, rules, events, now, op, ok, region, shown, prior
vars == <<live,agg,rules,events,now,op,ok,region,shown,prior>>
Configs == {"c1"}
Sources == {"code","ec2"}
Regions == {"r1","r2"}
MaxRules == 1
Retention == 1
Horizon == 2
State == <<live,agg,rules,events>>
RulesOf(c) == {x \in rules : x[1] = c}
Matching(r) == {c \in live : agg[c] = "NONE" /\ \E x \in rules : x = <<c,"code",r>>}

\* Configurations stored by an earlier release may exist with any aggregation.
Init == /\ live \in SUBSET Configs /\ agg \in [Configs -> {"NONE","SHORT"}] /\ rules = {} /\ events = {}
        /\ now = 0 /\ op = "none" /\ ok = TRUE /\ region = "r1" /\ shown = {}
        /\ prior = <<live, agg, {}, {}>>

\* A write is applied only when it is authorized, valid and durable.
Write(name, permitted, change) ==
  /\ prior' = State /\ op' = name /\ ok' = permitted
  /\ IF permitted THEN change ELSE UNCHANGED <<live,agg,rules,events>>
  /\ UNCHANGED <<now,region,shown>>

Create(c, p) == c \notin live /\ Write("create", p, live' = live \cup {c} /\ agg' = [agg EXCEPT ![c] = "NONE"] /\ UNCHANGED <<rules,events>>)
SetNone(c, p) == c \in live /\ Write("update", p, agg' = [agg EXCEPT ![c] = "NONE"] /\ UNCHANGED <<live,rules,events>>)
AddRule(c, s, r, p) ==
  /\ c \in live /\ <<c,s,r>> \notin rules
  /\ Write("rule", p /\ Cardinality(RulesOf(c)) < MaxRules, rules' = rules \cup {<<c,s,r>>} /\ UNCHANGED <<live,agg,events>>)
DropRule(x, p) == x \in rules /\ Write("unrule", p, rules' = rules \ {x} /\ UNCHANGED <<live,agg,events>>)
Delete(c, p) ==
  c \in live /\ Write("delete", p, /\ live' = live \ {c} /\ rules' = {x \in rules : x[1] # c}
                                   /\ events' = {e \in events : e[1] # c} /\ UNCHANGED agg)
\* An actual CodeCommit branch change in Region r, recorded in one transaction.
Change(r, p) ==
  /\ Write("change", p, events' = events \cup {<<c, r, now>> : c \in Matching(r)} /\ UNCHANGED <<live,agg,rules>>)
  /\ region' = r
Tick == now < Horizon /\ now' = now + 1 /\ op' = "tick" /\ UNCHANGED <<live,agg,rules,events,ok,region,shown,prior>>
Read(r) == /\ op' = "read" /\ region' = r
           /\ shown' = {e \in events : e[2] = r /\ now - e[3] < Retention}
           /\ UNCHANGED <<live,agg,rules,events,now,ok,prior>>

Next == \/ \E c \in Configs, p \in BOOLEAN : Create(c, p) \/ SetNone(c, p) \/ Delete(c, p)
        \/ \E c \in Configs, s \in Sources, r \in Regions, p \in BOOLEAN : AddRule(c, s, r, p)
        \/ \E x \in rules, p \in BOOLEAN : DropRule(x, p)
        \/ \E r \in Regions, p \in BOOLEAN : Change(r, p) \/ Read(r)
        \/ Tick

TypeOK == /\ live \subseteq Configs /\ agg \in [Configs -> {"NONE","SHORT"}]
          /\ rules \subseteq Configs \X Sources \X Regions /\ events \subseteq Configs \X Regions \X (0..Horizon)
          /\ now \in 0..Horizon /\ ok \in BOOLEAN /\ region \in Regions
FailedWriteFrame == ~ok => State = prior
MatchOnly == (op = "change" /\ ok) =>
  events \ prior[4] = {<<c, region, now>> : c \in {d \in prior[1] : prior[2][d] = "NONE" /\ \E x \in prior[3] : x = <<d,"code",region>>}} \ prior[4]
RegionalRead == op = "read" => \A e \in shown : e[2] = region
RetainedRead == op = "read" => \A e \in shown : now - e[3] < Retention
CompleteRead == op = "read" => \A e \in events : (e[2] = region /\ now - e[3] < Retention) => e \in shown
Cascade == /\ \A x \in rules : x[1] \in live
           /\ \A e \in events : e[1] \in live
RuleQuota == \A c \in Configs : Cardinality(RulesOf(c)) <= MaxRules
=============================================================================
