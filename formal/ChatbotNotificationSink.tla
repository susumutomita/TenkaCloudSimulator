---------------------- MODULE ChatbotNotificationSink ----------------------
EXTENDS Naturals, FiniteSets
\* Amazon Chime webhook configurations name SNS topics. A publication on a
\* topic either fails, recording nothing, or records its message and, in the
\* same step, one delivery for every configuration that names the topic at
\* that instant. Deleting a configuration removes its deliveries. Nothing is
\* posted to a chat client, so no action has an external effect to model.
\* published is the history of recorded publications; a delivery keeps its
\* own copy of the message, so deleting a topic is not modeled.
Configs == {"c1","c2"}
Topics == {"t1","t2"}
Messages == {"m1","m2","m3"}
VARIABLES live, topicsOf, published, deliveries, last
vars == <<live, topicsOf, published, deliveries, last>>

NoPublish == [msg |-> "none", topic |-> "none", ok |-> TRUE, snapLive |-> {}, snapTopics |-> [c \in Configs |-> {}], delivered |-> {}, changed |-> FALSE]

Init == /\ live = {} /\ topicsOf = [c \in Configs |-> {}] /\ published = {}
        /\ deliveries = {} /\ last = NoPublish

Create(c, ts) == /\ c \notin live /\ live' = live \cup {c} /\ topicsOf' = [topicsOf EXCEPT ![c] = ts]
                 /\ UNCHANGED <<published, deliveries, last>>
Update(c, ts) == /\ c \in live /\ topicsOf' = [topicsOf EXCEPT ![c] = ts]
                 /\ UNCHANGED <<live, published, deliveries, last>>
Delete(c) == /\ c \in live /\ live' = live \ {c} /\ topicsOf' = [topicsOf EXCEPT ![c] = {}]
             /\ deliveries' = {d \in deliveries : d[1] # c}
             /\ UNCHANGED <<published, last>>
Subscribers(t) == {c \in live : t \in topicsOf[c]}
Publish(m, t, ok) ==
  /\ m \notin {p[1] : p \in published}
  /\ IF ok
     THEN /\ published' = published \cup {<<m, t>>}
          /\ deliveries' = deliveries \cup {<<c, m>> : c \in Subscribers(t)}
     ELSE /\ published' = published
          /\ deliveries' = deliveries
  /\ last' = [msg |-> m, topic |-> t, ok |-> ok, snapLive |-> live, snapTopics |-> topicsOf,
              delivered |-> {d[1] : d \in {e \in deliveries' : e[2] = m}},
              changed |-> published' # published \/ deliveries' # deliveries]
  /\ UNCHANGED <<live, topicsOf>>

Next == \/ \E c \in Configs, ts \in SUBSET Topics : Create(c, ts) \/ Update(c, ts)
        \/ \E c \in Configs : Delete(c)
        \/ \E m \in Messages, t \in Topics, ok \in BOOLEAN : Publish(m, t, ok)

TypeOK == /\ live \subseteq Configs /\ published \subseteq Messages \X Topics
          /\ deliveries \subseteq Configs \X Messages
\* Every delivery comes from a recorded publication.
DeliveredHasMessage == \A d \in deliveries : \E p \in published : p[1] = d[2]
\* A recorded publication reaches exactly the configurations naming its topic.
ExactFanout == last.ok /\ last.msg # "none" =>
               last.delivered = {c \in last.snapLive : last.topic \in last.snapTopics[c]}
\* A failed publication records neither the message nor any delivery.
NoFailedRecord == ~last.ok => ~last.changed
\* Only existing configurations hold deliveries.
OnlyLiveConfigs == \A d \in deliveries : d[1] \in live
====
