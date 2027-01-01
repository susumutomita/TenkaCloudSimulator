//! Subscriptions: their settings and their life.
use super::*;

#[derive(Serialize, Deserialize, Clone, Default)]
#[serde(rename_all = "camelCase", default)]
pub(super) struct SubscriptionSpec {
    #[serde(skip_serializing_if = "is_default")]
    pub ack_deadline_seconds: i64,
    #[serde(skip_serializing_if = "is_default")]
    pub retain_acked_messages: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    message_retention_duration: Option<String>,
    #[serde(skip_serializing_if = "Map::is_empty")]
    labels: Map<String, Value>,
    #[serde(skip_serializing_if = "is_default")]
    pub enable_message_ordering: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    expiration_policy: Option<Expiration>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub filter: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub dead_letter_policy: Option<DeadLetters>,
    #[serde(skip_serializing_if = "Option::is_none")]
    retry_policy: Option<Retry>,
    #[serde(skip_serializing_if = "is_default")]
    pub enable_exactly_once_delivery: bool,
}

#[derive(Serialize, Deserialize, Clone, Default)]
#[serde(default)]
struct Expiration {
    #[serde(skip_serializing_if = "Option::is_none")]
    ttl: Option<String>,
}

#[derive(Serialize, Deserialize, Clone, Default)]
#[serde(rename_all = "camelCase", default)]
pub(super) struct DeadLetters {
    pub dead_letter_topic: String,
    #[serde(skip_serializing_if = "is_default")]
    pub max_delivery_attempts: i64,
}

#[derive(Serialize, Deserialize, Clone, Default)]
#[serde(rename_all = "camelCase", default)]
struct Retry {
    #[serde(skip_serializing_if = "Option::is_none")]
    minimum_backoff: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    maximum_backoff: Option<String>,
}

pub(super) struct Subscription {
    pub seq: i64,
    pub id: String,
    pub topic: i64,
    pub detached: bool,
    expires: i64,
    pub spec: SubscriptionSpec,
    /// None when the topic was deleted.
    pub of: Option<Topic>,
    /// The time of publication before which it has nothing.
    pub horizon: i64,
}

#[rustfmt::skip]
const SUBSCRIPTION: Fields = &[
    ("name", Kind::Text),
    ("topic", Kind::Text),
    ("pushConfig", Kind::Object(&[])), // empty: a pull subscription
    ("ackDeadlineSeconds", Kind::Int64),
    ("retainAckedMessages", Kind::Flag),
    ("messageRetentionDuration", Kind::Duration),
    ("labels", Kind::Labels),
    ("enableMessageOrdering", Kind::Flag),
    ("expirationPolicy", Kind::Object(&[("ttl", Kind::Duration)])),
    ("filter", Kind::Text),
    ("deadLetterPolicy", Kind::Object(&[("deadLetterTopic", Kind::Text), ("maxDeliveryAttempts", Kind::Int64)])),
    ("retryPolicy", Kind::Object(&[("minimumBackoff", Kind::Duration), ("maximumBackoff", Kind::Duration)])),
    ("enableExactlyOnceDelivery", Kind::Flag),
    ("detached", Kind::Any),
    ("state", Kind::Any),
    ("topicMessageRetentionDuration", Kind::Any),
];
const WHY: &str = "a subscription of the simulator is pulled. It sends nothing to an endpoint, BigQuery, Cloud Storage or Bigtable, and has no transform or tag.";

const CHANGEABLE: &[&str] = &[
    "ackDeadlineSeconds",
    "retainAckedMessages",
    "messageRetentionDuration",
    "labels",
    "expirationPolicy",
    "deadLetterPolicy",
    "retryPolicy",
    "enableExactlyOnceDelivery",
];

impl SubscriptionSpec {
    fn settings(&self) -> Result<rules::Settings> {
        let expiry = self.expiration_policy.as_ref();
        let retry = self.retry_policy.as_ref();
        Ok(rules::Settings {
            ack_deadline: self.ack_deadline_seconds,
            exactly_once: self.enable_exactly_once_delivery,
            ordered: self.enable_message_ordering,
            retention: time(self.message_retention_duration.as_ref())?,
            expiry: expiry.map(|p| time(p.ttl.as_ref())).transpose()?,
            attempts: self
                .dead_letter_policy
                .as_ref()
                .map(|p| p.max_delivery_attempts),
            backoff: retry
                .map(|p| {
                    let least = time(p.minimum_backoff.as_ref())?;
                    Ok::<_, Fault>((least, time(p.maximum_backoff.as_ref())?))
                })
                .transpose()?,
        })
    }

    /// The specification with its defaults. The topics are checked by the caller.
    fn checked(mut self, given: &str, id: &str) -> Result<Self> {
        if !["", &name("subscriptions", id)].contains(&given) {
            return Err(wrong(
                "Subscription.name differs from the name in the path.",
            ));
        }
        let settings = self.settings()?.checked()?;
        self.ack_deadline_seconds = settings.ack_deadline;
        self.message_retention_duration = settings.retention.map(seconds_text);
        self.expiration_policy = settings.expiry.map(|ttl| Expiration {
            ttl: ttl.map(seconds_text),
        });
        if let (Some(policy), Some(attempts)) = (&mut self.dead_letter_policy, settings.attempts) {
            policy.max_delivery_attempts = attempts;
        }
        self.retry_policy = settings.backoff.map(|(least, most)| Retry {
            minimum_backoff: least.map(seconds_text),
            maximum_backoff: most.map(seconds_text),
        });
        Filter::parse(&self.filter)?;
        Ok(self)
    }

    /// The milliseconds to wait after so many failed deliveries.
    pub fn backoff(&self, failures: i64) -> Result<i64> {
        Ok(match self.settings()?.backoff {
            Some((Some(least), Some(most))) => rules::backoff((least, most), failures),
            _ => 0,
        })
    }

    /// When an unused subscription is deleted, 0 for never.
    fn expiry(&self, now: i64) -> Result<i64> {
        let ttl = self.settings()?.expiry.flatten();
        Ok(ttl.map_or(0, |ttl| rules::shifted(now, ttl)))
    }
}

impl Subscription {
    pub fn shown(&self) -> Result<Value> {
        let mut reply = members(&self.spec)?;
        reply.insert("name".into(), name("subscriptions", &self.id).into());
        reply.insert("topic".into(), Topic::name_of(self.of.as_ref()).into());
        reply.insert("state".into(), "ACTIVE".into());
        reply.insert("pushConfig".into(), json!({}));
        if self.detached {
            reply.insert("detached".into(), true.into());
        }
        let kept = self.of.as_ref();
        if let Some(kept) = kept.and_then(|t| t.spec.message_retention_duration.as_ref()) {
            reply.insert("topicMessageRetentionDuration".into(), kept.as_str().into());
        }
        Ok(Value::Object(reply))
    }

    pub fn attached(&self) -> Result<()> {
        Ok(rules::attached(&self.id, self.detached)?)
    }
}

impl State<'_> {
    /// The subscriptions that the condition selects, in the order of their IDs.
    pub fn subscriptions(
        &self,
        condition: &str,
        value: impl rusqlite::ToSql,
    ) -> Result<Vec<Subscription>> {
        let found = self.rows(
            &format!(
                "SELECT seq,id,topic,detached,expires,spec FROM gcp_pubsub_subscriptions
                 WHERE project=? AND {condition} ORDER BY id"
            ),
            params![PROJECT, value],
            |r| {
                let spec: String = r.get(5)?;
                let numbers: [i64; 3] = [r.get(0)?, r.get(2)?, r.get(4)?];
                Ok((numbers, r.get(1)?, r.get(3)?, spec))
            },
        )?;
        found
            .into_iter()
            .map(|([seq, topic, expires], id, detached, spec)| {
                let spec: SubscriptionSpec = serde_json::from_str(&spec)?;
                let of = self.find_topic("seq", topic)?;
                let own = time(spec.message_retention_duration.as_ref())?
                    .ok_or("a stored subscription is damaged")?;
                // What the topic retains is available to every subscription of it.
                let kept = own.max(of.as_ref().map_or(0, |t| t.retention));
                Ok(Subscription {
                    horizon: rules::shifted(self.now, -kept),
                    seq,
                    id,
                    topic,
                    detached,
                    expires,
                    spec,
                    of,
                })
            })
            .collect()
    }

    pub fn subscription(&self, id: &str) -> Result<Subscription> {
        self.subscriptions("id=?", id)?
            .pop()
            .ok_or_else(|| absent("subscriptions", id))
    }

    /// A subscription that a subscriber works with, which starts the clock of its
    /// expiration again.
    pub fn used(&self, id: &str) -> Result<Subscription> {
        let s = self.subscription(id)?;
        let expires = s.spec.expiry(self.now)?;
        // The clock runs for a day at least, so a minute more or less is not written.
        if expires - s.expires >= MINUTE {
            self.tx.execute(
                "UPDATE gcp_pubsub_subscriptions SET expires=? WHERE seq=?",
                [expires, s.seq],
            )?;
        }
        Ok(s)
    }

    /// Finds the dead-letter topic, which must exist.
    fn check_dead_letters(&self, spec: &SubscriptionSpec, from: i64) -> Result<()> {
        const MEMBER: &str = "Subscription.deadLetterPolicy.deadLetterTopic";
        let Some(policy) = &spec.dead_letter_policy else {
            return Ok(());
        };
        if self.refer_topic(MEMBER, &policy.dead_letter_topic)?.seq == from {
            return Err(wrong(
                "The dead-letter topic must differ from the topic of the subscription.",
            ));
        }
        Ok(())
    }

    pub fn create_subscription(&self, id: &str, body: &[u8]) -> Result<Value> {
        let given = decode(body, "Subscription", WHY, SUBSCRIPTION)?;
        if given.get("detached") == Some(&Value::Bool(true)) {
            return Err(wrong(
                "A subscription is created attached. subscriptions.detach detaches it.",
            ));
        }
        let spec: SubscriptionSpec = typed(given.clone())?;
        let spec = spec.checked(text(&given, "name"), id)?;
        self.absent("subscriptions", id)?;
        let topic = self.refer_topic("Subscription.topic", text(&given, "topic"))?;
        self.check_dead_letters(&spec, topic.seq)?;
        self.room_for("subscriptions", rules::MOST_SUBSCRIPTIONS)?;
        rules::attach(self.tx.query_row(
            "SELECT count(*) FROM gcp_pubsub_subscriptions WHERE topic=? AND detached=0",
            [topic.seq],
            |r| r.get(0),
        )?)?;
        self.tx.execute(
            "INSERT INTO gcp_pubsub_subscriptions(project,id,topic,expires,spec) VALUES(?,?,?,?,?)",
            params![
                PROJECT,
                id,
                topic.seq,
                spec.expiry(self.now)?,
                rest::go_json(&spec)?
            ],
        )?;
        self.subscription(id)?.shown()
    }

    pub fn list_subscriptions(&self, query: &BTreeMap<String, String>) -> Result<Value> {
        let all = self
            .subscriptions("?", 1)?
            .iter()
            .map(Subscription::shown)
            .collect::<Result<Vec<_>>>()?;
        let key = |s: &Value| s["name"].as_str().unwrap_or_default().to_owned();
        list(query, "subscriptions", MOST_PAGE, all, key, Value::clone)
    }

    pub fn patch_subscription(&self, id: &str, body: &[u8]) -> Result<Value> {
        const REQUEST: Fields = &[
            ("subscription", Kind::Object(SUBSCRIPTION)),
            ("updateMask", Kind::Text),
        ];
        let mut given = decode(body, "UpdateSubscriptionRequest", WHY, REQUEST)?;
        let change = inner(&mut given, "subscription");
        let named = text(&change, "name").to_owned();
        let change: SubscriptionSpec = typed(change)?;
        let old = self.used(id)?;
        let merged: SubscriptionSpec = typed(merge(
            text(&given, "updateMask"),
            CHANGEABLE,
            SUBSCRIPTION,
            &members(&old.spec)?,
            &members(&change)?,
        )?)?;
        let spec = merged.checked(&named, id)?;
        let letters = |s: &SubscriptionSpec| {
            let policy = s.dead_letter_policy.as_ref();
            policy.map(|p| p.dead_letter_topic.clone())
        };
        // Another change of the subscription may come after the end of the topic.
        if letters(&spec).is_none() || letters(&spec) != letters(&old.spec) {
            self.check_dead_letters(&spec, old.topic)?;
        }
        one(self.tx.execute(
            "UPDATE gcp_pubsub_subscriptions SET spec=?,expires=? WHERE seq=?",
            params![rest::go_json(&spec)?, spec.expiry(self.now)?, old.seq],
        )?)?;
        if !spec.retain_acked_messages {
            self.tx.execute(
                "DELETE FROM gcp_pubsub_deliveries WHERE subscription=? AND state='acked'",
                [old.seq],
            )?;
            self.collect(old.topic)?;
        }
        self.subscription(id)?.shown()
    }

    pub fn delete_subscription(&self, id: &str) -> Result<Value> {
        let s = self.subscription(id)?;
        self.tx
            .execute("DELETE FROM gcp_pubsub_subscriptions WHERE seq=?", [s.seq])?;
        self.collect(s.topic)?;
        Ok(json!({}))
    }

    pub fn detach(&self, id: &str) -> Result<Value> {
        let s = self.used(id)?;
        for statement in [
            "UPDATE gcp_pubsub_subscriptions SET detached=1 WHERE seq=?",
            "DELETE FROM gcp_pubsub_deliveries WHERE subscription=?",
        ] {
            self.tx.execute(statement, [s.seq])?;
        }
        self.collect(s.topic)?;
        Ok(json!({}))
    }
}
