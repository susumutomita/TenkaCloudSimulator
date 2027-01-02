//! A snapshot holds its explicit backlog and every message issued later.
//! Topic sequence numbers (not reusable names) identify the stream.
use super::*;
use crate::message::{self, Kind};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

const WHY: &str = "a snapshot of the simulator has a name, labels and a subscription.";
const SNAPSHOT: message::Fields = &[
    ("name", Kind::Text),
    ("labels", Kind::Labels),
    ("topic", Kind::Any),
    ("expireTime", Kind::Any),
];

// Go stores absent and empty labels as JSON null, and omits them on reads.
fn labels(doc: &serde_json::Map<String, Value>) -> String {
    doc.get("labels")
        .filter(|labels| labels.as_object().is_some_and(|m| !m.is_empty()))
        .map_or_else(|| "null".to_owned(), Value::to_string)
}

struct Snapshot {
    seq: i64,
    topic: i64,
    after: i64,
    expires: i64,
    labels: Value,
}
fn load(tx: &Transaction<'_>, id: &str) -> Result<Snapshot> {
    let (seq,topic,after,expires,labels)=tx.query_row(
        "SELECT seq,topic,after,expires,labels FROM gcp_pubsub_snapshots WHERE project=? AND id=?",
        [PROJECT.get(),id],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?,r.get(3)?,r.get::<_,String>(4)?))
    ).optional()?.ok_or(MISSING)?;
    let labels = serde_json::from_str(&labels).map_err(|_| INTERNAL)?;
    Ok(Snapshot {
        seq,
        topic,
        after,
        expires,
        labels,
    })
}
pub(super) fn describe(tx: &Transaction<'_>, id: &str) -> Result<Value> {
    let s = load(tx, id)?;
    let topic = tx
        .query_row(
            "SELECT id FROM gcp_pubsub_topics WHERE project=? AND seq=?",
            params![PROJECT, s.topic],
            |r| r.get::<_, String>(0),
        )
        .optional()?;
    let name = topic
        .map(|id| resource("topics", &id))
        .unwrap_or_else(|| "_deleted-topic_".into());
    let mut doc = json!({"name":resource("snapshots",id),"topic":name,"expireTime":messages::stamp(s.expires)?});
    if s.labels.as_object().is_some_and(|m| !m.is_empty()) {
        doc["labels"] = s.labels
    }
    Ok(doc)
}
fn source<'a>(collection: &str, name: &'a str) -> Result<&'a str> {
    name.strip_prefix(&resource(collection, ""))
        .filter(|id| valid_id(collection, id))
        .ok_or(INVALID)
}
pub(super) fn create(tx: &Transaction<'_>, q: &Checked<'_>, id: &str, now: i64) -> Result<Value> {
    let doc = message::decode(
        q.body,
        "CreateSnapshotRequest",
        WHY,
        &[("subscription", Kind::Text), ("labels", Kind::Labels)],
    )
    .map_err(|_| INVALID)?;
    let from = source(
        "subscriptions",
        doc.get("subscription")
            .and_then(Value::as_str)
            .ok_or(INVALID)?,
    )?;
    let (exists, count): (bool, i64) = tx.query_row(
        "SELECT coalesce(max(id=?),0),count(*) FROM gcp_pubsub_snapshots WHERE project=?",
        [id, PROJECT.get()],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if exists {
        return Err(CONFLICT);
    }
    let s = active(tx, from, now)?;
    if count >= 50 {
        return Err(FULL);
    }
    // settle() has already trimmed deliveries outside the subscription's retention window.
    const BACKLOG: &str =
        " FROM gcp_pubsub_deliveries d JOIN gcp_pubsub_messages m ON m.seq=d.message
        WHERE d.subscription=? AND d.state<>'acked' AND m.topic=? AND m.project=?";
    let oldest: Option<i64> = tx.query_row(
        &format!("SELECT min(m.published){BACKLOG}"),
        params![s.seq, s.topic, PROJECT],
        |r| r.get(0),
    )?;
    let expires = oldest
        .unwrap_or(now)
        .checked_add(RETENTION_MS)
        .ok_or(INTERNAL)?;
    if expires < now + 3600000 {
        return Err(Error(
            400,
            "FAILED_PRECONDITION",
            "The subscription does not keep the messages that this needs.",
        ));
    }
    let seq:i64=tx.query_row("INSERT INTO gcp_pubsub_snapshots(project,id,topic,after,expires,labels)
        VALUES(?,?,?,coalesce((SELECT message FROM gcp_pubsub_issued WHERE id=1),0),?,?) RETURNING seq",
        params![PROJECT,id,s.topic,expires,labels(&doc)],|r|r.get(0))?;
    tx.execute(
        &format!(
            "INSERT INTO gcp_pubsub_snapshot_messages(snapshot,message) SELECT ?,m.seq{BACKLOG}"
        ),
        params![seq, s.seq, s.topic, PROJECT],
    )?;
    describe(tx, id)
}

pub(super) fn patch(tx: &Transaction<'_>, q: &Checked<'_>, id: &str) -> Result<Value> {
    let doc = message::decode(
        q.body,
        "UpdateSnapshotRequest",
        WHY,
        &[
            ("snapshot", Kind::Object(SNAPSHOT)),
            ("updateMask", Kind::Text),
        ],
    )
    .map_err(|_| INVALID)?;
    let current = load(tx, id)?;
    let empty = serde_json::Map::new();
    let given = doc
        .get("snapshot")
        .and_then(Value::as_object)
        .unwrap_or(&empty);
    let mask = doc
        .get("updateMask")
        .and_then(Value::as_str)
        .unwrap_or_default();
    let stored = serde_json::Map::from_iter([("labels".to_owned(), current.labels)]);
    let changed =
        message::merge(mask, &["labels"], SNAPSHOT, &stored, given).map_err(|_| INVALID)?;
    one(tx.execute(
        "UPDATE gcp_pubsub_snapshots SET labels=? WHERE seq=?",
        params![labels(&changed), current.seq],
    )?)?;
    describe(tx, id)
}

pub(super) fn seek(
    tx: &Transaction<'_>,
    q: &Checked<'_>,
    s: &Subscription,
    now: i64,
) -> Result<Value> {
    let doc = object(q, &[("snapshot", Shape::Text), ("time", Shape::Text)])?;
    let name = doc["snapshot"].as_str().unwrap_or("");
    let (snapshot, after, from) = match (name.is_empty(), doc["time"].as_str()) {
        (false, None) => {
            let snap = load(tx, source("snapshots", name)?)?;
            if snap.topic != s.topic {
                return Err(INVALID);
            }
            (Some(snap.seq), Some(snap.after), None)
        }
        (true, Some(text)) if text.len() <= 62 => {
            let instant = OffsetDateTime::parse(text, &Rfc3339).map_err(|_| INVALID)?;
            if instant.year() < 1 {
                return Err(INVALID);
            }
            (
                None,
                None,
                Some(instant.unix_timestamp_nanos().div_euclid(1_000_000) as i64),
            )
        }
        _ => return Err(INVALID),
    };
    // A time seek may only recover messages still held by this subscription.
    // A snapshot seek can also introduce a backlog into a different subscription.
    let mut stmt = tx.prepare(
        "SELECT m.seq,d.message IS NOT NULL,
        m.published>=?1 AND (CASE WHEN ?2 IS NULL THEN d.message IS NOT NULL AND m.published>=?3
        ELSE m.seq>?4 OR EXISTS(SELECT 1 FROM gcp_pubsub_snapshot_messages x
          WHERE x.snapshot=?2 AND x.message=m.seq) END), m.attributes
        FROM gcp_pubsub_messages m LEFT JOIN gcp_pubsub_deliveries d
        ON d.message=m.seq AND d.subscription=?5 WHERE m.project=?6 AND m.topic=?7",
    )?;
    let mut rows = stmt.query(params![
        now - s.retention,
        snapshot,
        from,
        after,
        s.seq,
        PROJECT,
        s.topic
    ])?;
    let mut decisions = Vec::new();
    while let Some(row) = rows.next()? {
        let wanted = row.get::<_, bool>(2)?
            && (s.filter.text.is_empty()
                || s.filter.matches(
                    &serde_json::from_str(&row.get::<_, String>(3)?).map_err(|_| INTERNAL)?,
                ));
        decisions.push((row.get::<_, i64>(0)?, row.get::<_, bool>(1)?, wanted));
    }
    drop(rows);
    for (seq, held, wanted) in decisions {
        if wanted {
            one(tx.execute(
                "INSERT INTO gcp_pubsub_deliveries(subscription,message,state,due)
             VALUES(?,?,'ready',0) ON CONFLICT(subscription,message) DO UPDATE SET
             state='ready',due=0,failures=0,lease=''",
                params![s.seq, seq],
            )?)?;
        } else if held {
            let sql = if s.retain {
                "UPDATE gcp_pubsub_deliveries SET state='acked',lease='' WHERE subscription=? AND message=?"
            } else {
                "DELETE FROM gcp_pubsub_deliveries WHERE subscription=? AND message=?"
            };
            one(tx.execute(sql, params![s.seq, seq])?)?;
        }
    }
    collect(tx)?;
    Ok(json!({}))
}
