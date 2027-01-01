use super::*;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

struct Message {
    data: Vec<u8>,
    attributes: String,
    ordering: String,
    targets: Vec<i64>,
}
impl Message {
    fn bytes(&self) -> usize {
        self.data.len() + self.attributes.len() + self.ordering.len()
    }
}
fn read(q: &Checked<'_>, subscriptions: &[Subscription]) -> Result<Vec<Message>> {
    use Shape::*;
    let doc = object(
        q,
        &[(
            "messages",
            List(&Object(&[
                ("data", Text),
                ("attributes", Map(&Text)),
                ("orderingKey", Text),
            ])),
        )],
    )?;
    let given = doc["messages"].as_array().ok_or(INVALID)?;
    if !(1..=MAX_MESSAGES).contains(&given.len()) {
        return Err(INVALID);
    }
    let mut total = 0;
    let mut result: Vec<Message> = Vec::new();
    for v in given {
        let ordering = v["orderingKey"].as_str().unwrap_or_default();
        if ordering.len() > 1024 || result.first().is_some_and(|m| m.ordering != ordering) {
            return Err(INVALID);
        }
        let raw = v["data"]
            .as_str()
            .unwrap_or_default()
            .trim_end_matches('=')
            .replace('-', "+")
            .replace('_', "/");
        let data = STANDARD_NO_PAD.decode(raw).map_err(|_| INVALID)?;
        total += data.len() + ordering.len();
        let attrs = v["attributes"].as_object();
        if data.is_empty() && attrs.is_none_or(|m| m.is_empty()) {
            return Err(INVALID);
        }
        if let Some(map) = attrs {
            if map.len() > 100 {
                return Err(INVALID);
            }
            for (key, value) in map {
                let value = value.as_str().ok_or(INVALID)?;
                if !attribute(key, value) {
                    return Err(INVALID);
                }
                total += key.len() + value.len();
            }
        }
        if total > MAX_BYTES {
            return Err(INVALID);
        }
        let attributes = encode_attributes(&v["attributes"]);
        result.push(Message {
            data,
            attributes,
            ordering: ordering.into(),
            targets: subscriptions
                .iter()
                .filter(|s| s.filter.matches(&v["attributes"]))
                .map(|s| s.seq)
                .collect(),
        });
    }
    Ok(result)
}
pub(super) fn publish(
    tx: &Transaction<'_>,
    q: &Checked<'_>,
    topic: i64,
    now: i64,
) -> Result<Value> {
    let messages = read(q, &targets(tx, topic)?)?;
    let ids = store(tx, topic, now, &messages, None)?;
    Ok(json!({"messageIds":ids}))
}
fn encode_attributes(value: &Value) -> String {
    // Go encoding/json escapes these characters in the stored quota charge.
    value
        .to_string()
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029")
}
fn targets(tx: &Transaction<'_>, topic: i64) -> Result<Vec<Subscription>> {
    let mut stmt = tx.prepare(
        "SELECT id FROM gcp_pubsub_subscriptions
         WHERE project=? AND topic=? AND detached=0 ORDER BY id",
    )?;
    stmt.query_map(params![PROJECT, topic], |r| r.get::<_, String>(0))?
        .map(|id| subscription(tx, &id?))
        .collect()
}
fn store(
    tx: &Transaction<'_>,
    topic: i64,
    now: i64,
    mut messages: &[Message],
    partial: Option<&mut std::collections::BTreeSet<i64>>,
) -> Result<Vec<String>> {
    let keep: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_pubsub_snapshots WHERE topic=?)",
        [topic],
        |r| r.get(0),
    )?;

    // Even filtered-out messages consume IDs. Only retained ones consume quota.
    let retained = messages.iter().filter(|m| keep || !m.targets.is_empty());
    let count = retained.clone().count() as i64;
    if count > 0 {
        let size = retained.map(Message::bytes).sum::<usize>() as i64;
        let (room, bytes): (i64, i64) = tx.query_row(
            "SELECT min(10000-count(*),2000-count(*) FILTER(WHERE topic=?2)),
 min(67108864-coalesce(sum(bytes),0),16777216-coalesce(sum(bytes) FILTER(WHERE topic=?2),0))
 FROM gcp_pubsub_messages WHERE project=?1",
            params![PROJECT, topic],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if count > room || size > bytes {
            let full = partial.ok_or(FULL)?;
            full.insert(topic);
            let mut remaining = bytes;
            let fit = messages
                .iter()
                .take(room.max(0) as usize)
                .take_while(|m| {
                    remaining -= m.bytes() as i64;
                    remaining >= 0
                })
                .count();
            messages = &messages[..fit];
        }
    }
    if messages.is_empty() {
        return Ok(Vec::new());
    }
    let n = messages.len() as i64;
    let last: i64 = tx.query_row(
        "INSERT INTO gcp_pubsub_issued(id,message) VALUES(1,?)
        ON CONFLICT(id) DO UPDATE SET message=message+excluded.message RETURNING message",
        [n],
        |r| r.get(0),
    )?;
    if last < n {
        return Err(INTERNAL);
    }
    let mut ids = Vec::new();
    for (i, m) in messages.iter().enumerate() {
        let seq = last - n + 1 + i as i64;
        ids.push(seq.to_string());
        if !keep && m.targets.is_empty() {
            continue;
        }
        one(tx.execute("INSERT INTO gcp_pubsub_messages(seq,project,topic,published,bytes,ordering,attributes,data)
            VALUES(?,?,?,?,?,?,?,?)",params![seq,PROJECT,topic,now,m.bytes() as i64,m.ordering,m.attributes,m.data])?)?;
        for target in &m.targets {
            one(tx.execute(
                "INSERT INTO gcp_pubsub_deliveries(subscription,message,state,due)
                VALUES(?,?,'ready',0)",
                params![target, seq],
            )?)?;
        }
    }
    Ok(ids)
}
pub(super) fn stamp(ms: i64) -> Result<String> {
    let instant = OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
        .map_err(|_| INTERNAL)?;
    let mut text = instant.format(&Rfc3339).map_err(|_| INTERNAL)?;
    if ms % 1000 != 0 {
        text.truncate(19);
        text.push_str(&format!(".{:03}Z", ms.rem_euclid(1000)));
    }
    Ok(text)
}
pub(super) fn pull(
    tx: &Transaction<'_>,
    host: &dyn Host,
    q: &Checked<'_>,
    s: &Subscription,
    now: i64,
    wait: Option<&mut Option<std::time::Duration>>,
) -> Result<Value> {
    let doc = object(
        q,
        &[
            ("maxMessages", Shape::Integer),
            ("returnImmediately", Shape::Boolean),
        ],
    )?;
    let max = doc["maxMessages"]
        .as_i64()
        .filter(|n| *n > 0)
        .ok_or(INVALID)?
        .min(MAX_MESSAGES as i64);
    let mut statement = tx.prepare(
        "SELECT m.seq,m.published,m.bytes,m.ordering,m.attributes,m.data,d.state,d.due,d.failures
        FROM gcp_pubsub_deliveries d JOIN gcp_pubsub_messages m ON m.seq=d.message
        WHERE d.subscription=? AND d.state<>'acked' AND m.project=? AND m.topic=?
        ORDER BY m.seq",
    )?;
    let mut rows = statement.query(params![s.seq, PROJECT, s.topic])?;
    let mut out = Vec::new();
    let mut total = 0_i64;
    // A single response may take a run of ready messages on one key.
    // A previous outstanding delivery blocks only its own key.
    let mut blocked = std::collections::BTreeSet::new();
    while out.len() < max as usize
        && let Some(row) = rows.next()?
    {
        let key: String = row.get(3)?;
        let ordered = s.ordered && !key.is_empty();
        if row.get::<_, String>(6)? != "ready" || row.get::<_, i64>(7)? > now {
            if ordered {
                blocked.insert(key);
            }
            continue;
        }
        if ordered && blocked.contains(&key) {
            continue;
        }
        let seq: i64 = row.get(0)?;
        total = total.checked_add(row.get(2)?).ok_or(INTERNAL)?;
        if total > MAX_BYTES as i64 && !out.is_empty() {
            break;
        }
        let attrs: Option<std::collections::BTreeMap<String, String>> =
            serde_json::from_str(&row.get::<_, String>(4)?).map_err(|_| INTERNAL)?;
        let data: Vec<u8> = row.get(5)?;
        let mut message = json!({"messageId":seq.to_string(),"publishTime":stamp(row.get(1)?)?});
        if !key.is_empty() {
            message["orderingKey"] = json!(key)
        }
        if let Some(attrs) = attrs.filter(|a| !a.is_empty()) {
            message["attributes"] = json!(attrs)
        }
        if !data.is_empty() {
            message["data"] = json!(STANDARD.encode(data))
        }
        out.push((seq, message, row.get::<_, i64>(8)?));
    }
    drop(rows);
    // Never hold a database transaction while waiting for publishers.
    if out.is_empty() {
        if doc["returnImmediately"] != true {
            let wake = wait.ok_or(UNSERVED)?;
            let due: Option<i64> = tx.query_row(
                "SELECT min(d.due) FROM gcp_pubsub_deliveries d JOIN gcp_pubsub_subscriptions s ON d.subscription=s.seq
                WHERE s.project=? AND (d.state='leased' OR (d.subscription=? AND d.state='ready' AND d.due>?))",
                params![PROJECT,s.seq,now],
                |row| row.get(0),
            )?;
            let delay = due.map_or(10000, |t| t.saturating_sub(now).clamp(10, 10000));
            *wake = Some(std::time::Duration::from_millis(delay as u64));
        }
        return Ok(json!({}));
    }
    let mut received = Vec::new();
    for (seq, message, failures) in out {
        let mut nonce = [0u8; 12];
        host.random(&mut nonce).map_err(|_| INTERNAL)?;
        let lease = URL_SAFE_NO_PAD.encode(nonce);
        let mut id = s.seq.to_be_bytes().to_vec();
        id.extend(seq.to_be_bytes());
        id.extend(lease.as_bytes());
        one(tx.execute(
            "UPDATE gcp_pubsub_deliveries SET state='leased',due=?,lease=?
            WHERE subscription=? AND message=? AND state='ready'",
            params![now + s.deadline * 1000, lease, s.seq, seq],
        )?)?;
        let mut item = json!({"ackId":URL_SAFE_NO_PAD.encode(id),"message":message});
        if s.policy.dead.is_some() {
            item["deliveryAttempt"] = json!(failures + 1)
        }
        received.push(item);
    }
    Ok(json!({"receivedMessages":received}))
}
pub(super) fn answer(
    tx: &Transaction<'_>,
    q: &Checked<'_>,
    s: &Subscription,
    now: i64,
) -> Result<Value> {
    let subscription = s.seq;
    let ids_field = ("ackIds", Shape::List(&Shape::Text));
    let (doc, update) = if q.key().ends_with(":modifyAckDeadline") {
        let doc = object(q, &[ids_field, ("ackDeadlineSeconds", Shape::Integer)])?;
        let seconds = doc["ackDeadlineSeconds"].as_i64().unwrap_or(0);
        if !(0..=600).contains(&seconds) {
            return Err(INVALID);
        }
        (doc, Some(seconds))
    } else {
        (object(q, &[ids_field])?, None)
    };
    let ids = doc["ackIds"]
        .as_array()
        .filter(|a| !a.is_empty())
        .ok_or(INVALID)?;
    let mut stale = json!({});
    let mut current = std::collections::BTreeSet::new();
    for id in ids {
        let text = id.as_str().filter(|s| s.len() <= 43).ok_or(INVALID)?;
        let raw = URL_SAFE_NO_PAD.decode(text).map_err(|_| INVALID)?;
        if raw.len() <= 16 || raw[..8] != subscription.to_be_bytes() {
            return Err(INVALID);
        }
        let seq = i64::from_be_bytes(raw[8..16].try_into().map_err(|_| INVALID)?);
        let lease = std::str::from_utf8(&raw[16..]).map_err(|_| INVALID)?;
        let active: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM gcp_pubsub_deliveries
            WHERE subscription=? AND message=? AND lease=? AND state='leased' AND due>?)",
            params![subscription, seq, lease, now],
            |r| r.get(0),
        )?;
        if active {
            current.insert(seq);
        } else if s.policy.exact {
            stale[text] = json!("PERMANENT_FAILURE_INVALID_ACK_ID");
        }
    }
    if update == Some(0) {
        fail(
            tx,
            s,
            current.into_iter().map(|seq| (seq, now)).collect(),
            now,
            &mut Default::default(),
        )?;
    } else {
        for seq in current {
            if let Some(seconds) = update {
                one(tx.execute(
                    "UPDATE gcp_pubsub_deliveries SET due=? WHERE subscription=? AND message=?",
                    params![now + seconds * 1000, s.seq, seq],
                )?)?;
            } else if s.ordered {
                one(tx.execute("UPDATE gcp_pubsub_deliveries SET state='held',lease='' WHERE subscription=? AND message=?",params![s.seq,seq])?)?;
            } else {
                finish(tx, s, seq)?;
            }
        }
        if update.is_none() {
            ordering::advance(tx, s)?;
        }
    }
    collect(tx)?;
    // Unlike malformed input, stale IDs report a failure *after* committing valid IDs.
    if stale != json!({}) {
        return Ok(
            json!({"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Some acknowledgment IDs in the request were invalid. This could be because the acknowledgment IDs have expired or the acknowledgment IDs were malformed.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"EXACTLY_ONCE_ACKID_FAILURE","domain":"pubsub.googleapis.com","metadata":stale}]}}),
        );
    }
    Ok(json!({}))
}
fn finish(tx: &Transaction<'_>, s: &Subscription, seq: i64) -> Result<()> {
    let sql = if s.retain {
        "UPDATE gcp_pubsub_deliveries SET state='acked',lease='' WHERE subscription=? AND message=?"
    } else {
        "DELETE FROM gcp_pubsub_deliveries WHERE subscription=? AND message=?"
    };
    one(tx.execute(sql, params![s.seq, seq])?)
}

pub(super) fn expire(tx: &Transaction<'_>, now: i64) -> Result<bool> {
    let mut groups = std::collections::BTreeMap::<String, Vec<(i64, i64)>>::new();
    let mut stmt = tx.prepare(
        "SELECT s.id,d.message,d.due FROM gcp_pubsub_deliveries d
         JOIN gcp_pubsub_subscriptions s ON s.seq=d.subscription
         WHERE d.state='leased' AND d.due<=? AND s.project=? ORDER BY d.due LIMIT 1000",
    )?;
    let mut rows = stmt.query(params![now, PROJECT])?;
    while let Some(row) = rows.next()? {
        groups
            .entry(row.get(0)?)
            .or_default()
            .push((row.get(1)?, row.get(2)?));
    }
    drop(rows);
    let mut full = Default::default();
    let mut forwarded = false;
    for (id, entries) in groups {
        forwarded |= fail(tx, &subscription(tx, &id)?, entries, now, &mut full)?;
    }
    Ok(forwarded)
}
fn fail(
    tx: &Transaction<'_>,
    s: &Subscription,
    mut entries: Vec<(i64, i64)>,
    now: i64,
    full: &mut std::collections::BTreeSet<i64>,
) -> Result<bool> {
    entries.sort_unstable();
    let mut failed = vec![];
    let mut dead = vec![];
    let mut release = tx.prepare(
        "UPDATE gcp_pubsub_deliveries SET state='ready',lease='',failures=failures+1
         WHERE subscription=? AND message=? AND state='leased' RETURNING failures",
    )?;
    for (seq, at) in entries {
        let Some(count) = release
            .query_row(params![s.seq, seq], |r| r.get::<_, i64>(0))
            .optional()?
        else {
            continue;
        };
        one(tx.execute(
            "UPDATE gcp_pubsub_deliveries SET due=? WHERE subscription=? AND message=?",
            params![at + s.policy.delay(count), s.seq, seq],
        )?)?;
        failed.push(seq);
        if s.policy
            .dead
            .as_ref()
            .is_some_and(|(_, limit)| count >= *limit)
        {
            dead.push((seq, count));
        }
    }
    ordering::replay(tx, s, &failed)?;
    if !dead.is_empty()
        && let Some((id, _)) = &s.policy.dead
    {
        let to = match topic(tx, id) {
            Err(Error(404, _)) => return Ok(false),
            other => other?,
        };
        if full.contains(&to) {
            return Ok(false);
        }
        let subs = targets(tx, to)?;
        let mut read=tx.prepare("SELECT ordering,attributes,data,published FROM gcp_pubsub_messages WHERE seq=? AND topic=?")?;
        let mut batch = Vec::new();
        for &(seq, count) in &dead {
            let (ordering, raw, data, at): (String, String, Vec<u8>, i64) = read
                .query_row(params![seq, s.topic], |r| {
                    Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?))
                })?;
            let mut attrs: Value = serde_json::from_str(&raw).map_err(|_| INTERNAL)?;
            if !attrs.is_null() && !attrs.is_object() {
                return Err(INTERNAL);
            }
            attrs["CloudPubSubDeadLetterSourceDeliveryCount"] = json!(count.to_string());
            attrs["CloudPubSubDeadLetterSourceSubscription"] = json!(s.id);
            attrs["CloudPubSubDeadLetterSourceSubscriptionProject"] = json!(PROJECT);
            attrs["CloudPubSubDeadLetterSourceTopicPublishTime"] = json!(stamp(at)?);
            batch.push(Message {
                data,
                ordering,
                attributes: encode_attributes(&attrs),
                targets: subs
                    .iter()
                    .filter(|target| target.filter.matches(&attrs))
                    .map(|target| target.seq)
                    .collect(),
            });
        }
        let moved = store(tx, to, now, &batch, Some(full))?.len();
        for &(seq, _) in &dead[..moved] {
            finish(tx, s, seq)?;
        }
        if moved > 0 {
            ordering::advance(tx, s)?;
            collect(tx)?;
            return Ok(true);
        }
    }
    Ok(false)
}
