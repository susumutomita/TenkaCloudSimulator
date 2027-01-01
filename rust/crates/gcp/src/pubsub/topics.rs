//! Topics, and the names of what belongs to one.
use super::*;

#[derive(Serialize, Deserialize, Clone, Default)]
#[serde(rename_all = "camelCase", default)]
pub(super) struct TopicSpec {
    #[serde(skip_serializing_if = "Map::is_empty")]
    pub labels: Map<String, Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub message_retention_duration: Option<String>,
}

pub(super) struct Topic {
    pub seq: i64,
    pub id: String,
    pub spec: TopicSpec,
    /// How long it keeps every message, in nanoseconds, 0 for not at all.
    pub retention: i64,
}

// A client may send back what it read: state and satisfiesPzs have no use.
const TOPIC: Fields = &[
    ("name", Kind::Text),
    ("labels", Kind::Labels),
    ("messageRetentionDuration", Kind::Duration),
    ("state", Kind::Any),
    ("satisfiesPzs", Kind::Any),
];
const WHY: &str = "a topic of the simulator has a name, labels and messageRetentionDuration. It has no storage region, encryption key, schema, transform or source of ingestion to configure.";

impl Topic {
    pub fn shown(&self) -> Value {
        let mut reply = json!({"name": name("topics", &self.id), "state": "ACTIVE"});
        if !self.spec.labels.is_empty() {
            reply["labels"] = Value::Object(self.spec.labels.clone());
        }
        if let Some(kept) = &self.spec.message_retention_duration {
            reply["messageRetentionDuration"] = kept.as_str().into();
        }
        reply
    }

    /// What a subscription or a snapshot calls its topic.
    pub fn name_of(topic: Option<&Self>) -> String {
        topic.map_or_else(|| "_deleted-topic_".into(), |t| name("topics", &t.id))
    }
}

fn checked(given: Map<String, Value>, id: &str) -> Result<TopicSpec> {
    if !["", &name("topics", id)].contains(&text(&given, "name")) {
        return Err(wrong("Topic.name differs from the name in the path."));
    }
    let spec: TopicSpec = typed(given)?;
    rules::retention(
        "Topic.messageRetentionDuration",
        time(spec.message_retention_duration.as_ref())?,
    )?;
    Ok(spec)
}

fn read(row: &Row<'_>) -> rusqlite::Result<(i64, String, String)> {
    Ok((row.get(0)?, row.get(1)?, row.get(2)?))
}

fn loaded((seq, id, spec): (i64, String, String)) -> Result<Topic> {
    let spec: TopicSpec = serde_json::from_str(&spec)?;
    Ok(Topic {
        seq,
        id,
        retention: time(spec.message_retention_duration.as_ref())?.unwrap_or(0),
        spec,
    })
}

impl State<'_> {
    pub fn find_topic(&self, column: &str, value: impl rusqlite::ToSql) -> Result<Option<Topic>> {
        self.tx
            .query_row(
                &format!(
                    "SELECT seq,id,spec FROM gcp_pubsub_topics WHERE project=? AND {column}=?"
                ),
                params![PROJECT, value],
                read,
            )
            .optional()?
            .map(loaded)
            .transpose()
    }

    pub fn topic(&self, id: &str) -> Result<Topic> {
        self.find_topic("id", id)?
            .ok_or_else(|| absent("topics", id))
    }

    /// The topic that a member of a request names.
    pub fn refer_topic(&self, member: &str, name: &str) -> Result<Topic> {
        const FORM: &str = "TOPIC. The simulator has only this project.";
        self.topic(referred("topics", name, member, FORM)?)
    }

    pub fn create_topic(&self, id: &str, body: &[u8]) -> Result<Value> {
        let spec = checked(decode(body, "Topic", WHY, TOPIC)?, id)?;
        self.absent("topics", id)?;
        self.room_for("topics", rules::MOST_TOPICS)?;
        self.tx.execute(
            "INSERT INTO gcp_pubsub_topics(project,id,spec) VALUES(?,?,?)",
            params![PROJECT, id, rest::go_json(&spec)?],
        )?;
        Ok(self.topic(id)?.shown())
    }

    pub fn list_topics(&self, query: &BTreeMap<String, String>) -> Result<Value> {
        let all = self
            .rows(
                "SELECT seq,id,spec FROM gcp_pubsub_topics WHERE project=? ORDER BY id",
                [PROJECT.get()],
                read,
            )?
            .into_iter()
            .map(loaded)
            .collect::<Result<Vec<_>>>()?;
        let key = |t: &Topic| name("topics", &t.id);
        list(query, "topics", MOST_PAGE, all, key, Topic::shown)
    }

    pub fn patch_topic(&self, id: &str, body: &[u8]) -> Result<Value> {
        const REQUEST: Fields = &[("topic", Kind::Object(TOPIC)), ("updateMask", Kind::Text)];
        let mut given = decode(body, "UpdateTopicRequest", WHY, REQUEST)?;
        let spec = checked(inner(&mut given, "topic"), id)?;
        let topic = self.topic(id)?;
        let merged: TopicSpec = typed(merge(
            text(&given, "updateMask"),
            &["labels", "messageRetentionDuration"],
            TOPIC,
            &members(&topic.spec)?,
            &members(&spec)?,
        )?)?;
        one(self.tx.execute(
            "UPDATE gcp_pubsub_topics SET spec=? WHERE seq=?",
            params![rest::go_json(&merged)?, topic.seq],
        )?)?;
        self.collect(topic.seq)?;
        Ok(self.topic(id)?.shown())
    }

    pub fn delete_topic(&self, id: &str) -> Result<Value> {
        let topic = self.topic(id)?;
        self.tx
            .execute("DELETE FROM gcp_pubsub_topics WHERE seq=?", [topic.seq])?;
        self.collect(topic.seq)?;
        Ok(json!({}))
    }

    /// The names of the attached subscriptions or of the snapshots of a topic.
    pub fn names_of(
        &self,
        id: &str,
        table: &str,
        query: &BTreeMap<String, String>,
    ) -> Result<Value> {
        let topic = self.topic(id)?;
        let attached = if table == "subscriptions" {
            "AND detached=0"
        } else {
            ""
        };
        let all = self.rows(
            &format!(
                "SELECT id FROM gcp_pubsub_{table} WHERE project=? AND topic=? {attached} ORDER BY id"
            ),
            params![PROJECT, topic.seq],
            |r| Ok(name(table, &r.get::<_, String>(0)?)),
        )?;
        list(query, table, MOST_PAGE, all, String::clone, |name| {
            name.as_str().into()
        })
    }

    /// Removes the messages of a topic that nothing holds: no subscription, no
    /// snapshot and no retention of the topic itself.
    pub fn collect(&self, seq: i64) -> Result<()> {
        let horizon = self
            .find_topic("seq", seq)?
            .filter(|t| t.retention > 0)
            .map_or(i64::MAX, |t| rules::shifted(self.now, -t.retention));
        self.tx.execute(
            "DELETE FROM gcp_pubsub_messages WHERE topic=?1 AND published<?2
             AND NOT EXISTS(SELECT 1 FROM gcp_pubsub_deliveries d WHERE d.message=gcp_pubsub_messages.seq)
             AND NOT EXISTS(SELECT 1 FROM gcp_pubsub_snapshot_messages s WHERE s.message=gcp_pubsub_messages.seq)
             AND seq<=coalesce((SELECT min(after) FROM gcp_pubsub_snapshots WHERE topic=?1),?3)",
            [seq, horizon, i64::MAX],
        )?;
        Ok(())
    }
}
