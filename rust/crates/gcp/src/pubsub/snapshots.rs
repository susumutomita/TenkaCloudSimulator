//! Snapshots of the backlog of a subscription, and the seek to one or to a time.
use super::*;

pub(super) struct Snapshot {
    seq: i64,
    topic: i64,
    /// The last message that was published before it.
    after: i64,
    id: String,
    expires: i64,
    labels: Map<String, Value>,
    of: Option<Topic>,
}

const WHY: &str = "a snapshot of the simulator has a name, labels and a subscription.";
/// What a subscription has not acknowledged and can still deliver.
const BACKLOG: &str = "FROM gcp_pubsub_deliveries d JOIN gcp_pubsub_messages m ON m.seq=d.message
 WHERE d.subscription=? AND d.state<>'acked' AND m.published>=?";

impl Snapshot {
    pub fn shown(&self) -> Value {
        let mut reply = json!({
            "name": name("snapshots", &self.id),
            "topic": Topic::name_of(self.of.as_ref()),
            "expireTime": stamp(self.expires),
        });
        if !self.labels.is_empty() {
            reply["labels"] = Value::Object(self.labels.clone());
        }
        reply
    }
}

/// Labels as Go stores them, null when there are none.
fn stored(labels: &Map<String, Value>) -> Result<String> {
    Ok(if labels.is_empty() {
        "null".into()
    } else {
        rest::go_json(labels)?
    })
}

impl State<'_> {
    fn snapshots(&self, condition: &str, value: impl rusqlite::ToSql) -> Result<Vec<Snapshot>> {
        let found = self.rows(
            &format!(
                "SELECT seq,topic,after,expires,id,labels FROM gcp_pubsub_snapshots
                 WHERE project=? AND {condition} ORDER BY id"
            ),
            params![PROJECT, value],
            |r| {
                let numbers: [i64; 4] = [r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?];
                Ok((numbers, r.get(4)?, r.get::<_, String>(5)?))
            },
        )?;
        found
            .into_iter()
            .map(|([seq, topic, after, expires], id, labels)| {
                Ok(Snapshot {
                    seq,
                    topic,
                    after,
                    id,
                    expires,
                    labels: serde_json::from_str::<Option<_>>(&labels)?.unwrap_or_default(),
                    of: self.find_topic("seq", topic)?,
                })
            })
            .collect()
    }

    pub fn snapshot(&self, id: &str) -> Result<Snapshot> {
        self.snapshots("id=?", id)?
            .pop()
            .ok_or_else(|| absent("snapshots", id))
    }

    pub fn create_snapshot(&self, id: &str, body: &[u8]) -> Result<Value> {
        const REQUEST: Fields = &[("subscription", Kind::Text), ("labels", Kind::Labels)];
        let mut given = decode(body, "CreateSnapshotRequest", WHY, REQUEST)?;
        let source = referred(
            "subscriptions",
            text(&given, "subscription"),
            "CreateSnapshotRequest.subscription",
            "SUBSCRIPTION.",
        )?
        .to_owned();
        self.absent("snapshots", id)?;
        let from = self.used(&source)?;
        from.attached()?;
        self.room_for("snapshots", rules::MOST_SNAPSHOTS)?;
        let oldest = self.tx.query_row(
            &format!("SELECT min(m.published) {BACKLOG}"),
            [from.seq, from.horizon],
            |r| r.get(0),
        )?;
        let end = rules::snapshot_end(self.now, oldest)?;
        let seq: i64 = self.tx.query_row(
            "INSERT INTO gcp_pubsub_snapshots(project,id,topic,after,expires,labels)
             VALUES(?,?,?,coalesce((SELECT message FROM gcp_pubsub_issued),0),?,?) RETURNING seq",
            params![
                PROJECT,
                id,
                from.topic,
                end,
                stored(&inner(&mut given, "labels"))?
            ],
            |r| r.get(0),
        )?;
        self.tx.execute(
            &format!(
                "INSERT INTO gcp_pubsub_snapshot_messages(snapshot,message) SELECT ?,m.seq {BACKLOG}"
            ),
            [seq, from.seq, from.horizon],
        )?;
        Ok(self.snapshot(id)?.shown())
    }

    pub fn list_snapshots(&self, query: &BTreeMap<String, String>) -> Result<Value> {
        let all = self.snapshots("?", 1)?;
        let key = |s: &Snapshot| name("snapshots", &s.id);
        list(query, "snapshots", MOST_PAGE, all, key, Snapshot::shown)
    }

    pub fn patch_snapshot(&self, id: &str, body: &[u8]) -> Result<Value> {
        const SNAPSHOT: Fields = &[
            ("name", Kind::Text),
            ("labels", Kind::Labels),
            ("topic", Kind::Any),
            ("expireTime", Kind::Any),
        ];
        const REQUEST: Fields = &[
            ("snapshot", Kind::Object(SNAPSHOT)),
            ("updateMask", Kind::Text),
        ];
        let mut given = decode(body, "UpdateSnapshotRequest", WHY, REQUEST)?;
        let change = inner(&mut given, "snapshot");
        let snapshot = self.snapshot(id)?;
        let old = Map::from_iter([("labels".to_owned(), Value::Object(snapshot.labels))]);
        let mut merged = merge(
            text(&given, "updateMask"),
            &["labels"],
            SNAPSHOT,
            &old,
            &change,
        )?;
        one(self.tx.execute(
            "UPDATE gcp_pubsub_snapshots SET labels=? WHERE seq=?",
            params![stored(&inner(&mut merged, "labels"))?, snapshot.seq],
        )?)?;
        Ok(self.snapshot(id)?.shown())
    }

    pub fn delete_snapshot(&self, id: &str) -> Result<Value> {
        let s = self.snapshot(id)?;
        self.tx
            .execute("DELETE FROM gcp_pubsub_snapshots WHERE seq=?", [s.seq])?;
        self.collect(s.topic)?;
        Ok(json!({}))
    }

    pub fn seek(&self, id: &str, body: &[u8]) -> Result<Value> {
        const REQUEST: Fields = &[("time", Kind::Time), ("snapshot", Kind::Text)];
        let given = decode(
            body,
            "SeekRequest",
            "a seek has a time or a snapshot.",
            REQUEST,
        )?;
        let (at, named) = (text(&given, "time"), text(&given, "snapshot"));
        if at.is_empty() == named.is_empty() {
            return Err(wrong("SeekRequest must have either time or snapshot."));
        }
        let source = if named.is_empty() {
            None
        } else {
            let id = referred("snapshots", named, "SeekRequest.snapshot", "SNAPSHOT.")?;
            Some(id)
        };
        let s = self.used(id)?;
        s.attached()?;
        if let Some(source) = source {
            let snapshot = self.snapshot(source)?;
            if snapshot.topic != s.topic {
                return Err(wrong(
                    "The topic of the snapshot differs from that of the subscription.",
                ));
            }
            let backlog: BTreeSet<i64> = self
                .rows(
                    "SELECT message FROM gcp_pubsub_snapshot_messages WHERE snapshot=?",
                    [snapshot.seq],
                    |r| r.get(0),
                )?
                .into_iter()
                .collect();
            self.rewind(&s, |seq, _, _| {
                seq > snapshot.after || backlog.contains(&seq)
            })?;
        } else {
            let from = moment::parse(at).ok_or("a checked time is not one")?;
            let from = from.div_euclid(1_000_000) as i64;
            // What was acknowledged comes back only while the topic retains it.
            let kept =
                s.of.as_ref()
                    .filter(|t| t.retention > 0)
                    .map_or(i64::MAX, |t| rules::shifted(self.now, -t.retention));
            self.rewind(&s, |_, published, held| {
                published >= from && (held || published >= kept)
            })?;
        }
        Ok(json!({}))
    }

    /// Sets which messages of its topic a subscription still has to deliver. All
    /// of them start with no failed delivery and no deadline.
    fn rewind(&self, s: &Subscription, wanted: impl Fn(i64, i64, bool) -> bool) -> Result<()> {
        let filter = Filter::parse(&s.spec.filter)?;
        let all = self.rows(
            "SELECT m.seq,m.published,m.attributes,d.message IS NOT NULL FROM gcp_pubsub_messages m
             LEFT JOIN gcp_pubsub_deliveries d ON d.message=m.seq AND d.subscription=? WHERE m.topic=?",
            [s.seq, s.topic],
            |r| Ok((r.get(0)?, r.get(1)?, r.get::<_, String>(2)?, r.get(3)?)),
        )?;
        for (seq, published, attributes, held) in all {
            let again = published >= s.horizon
                && wanted(seq, published, held)
                && filter.matches(&messages::attributes(&attributes)?);
            if again {
                self.tx.execute(
                    "INSERT INTO gcp_pubsub_deliveries(subscription,message,state,due) VALUES(?,?,'ready',0)
                     ON CONFLICT(subscription,message) DO UPDATE SET state='ready',due=0,failures=0,lease=''",
                    [s.seq, seq],
                )?;
            } else if held {
                self.finish(s, seq)?;
            }
        }
        self.collect(s.topic)
    }
}
