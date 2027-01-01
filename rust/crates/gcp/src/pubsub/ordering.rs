//! An early acknowledgment is provisional while an earlier delivery with
//! the same nonempty ordering key is outstanding.
use super::*;
use std::collections::{BTreeMap, BTreeSet};

pub(super) fn advance(tx: &Transaction<'_>, s: &Subscription) -> Result<()> {
    if !s.ordered {
        return Ok(());
    }
    let mut pending = BTreeSet::new();
    let mut done = Vec::new();
    let mut stmt = tx.prepare(
        "SELECT d.message,d.state,m.ordering FROM gcp_pubsub_deliveries d
        JOIN gcp_pubsub_messages m ON m.seq=d.message
        WHERE d.subscription=? AND d.state<>'acked' ORDER BY d.message",
    )?;
    let mut rows = stmt.query([s.seq])?;
    while let Some(row) = rows.next()? {
        let key: String = row.get(2)?;
        if row.get::<_, String>(1)? == "held" && !pending.contains(&key) {
            done.push(row.get::<_, i64>(0)?);
        } else if !key.is_empty() {
            pending.insert(key);
        }
    }
    drop(rows);
    let sql = if s.retain {
        "UPDATE gcp_pubsub_deliveries SET state='acked',lease='' WHERE subscription=? AND message=?"
    } else {
        "DELETE FROM gcp_pubsub_deliveries WHERE subscription=? AND message=?"
    };
    let mut finish = tx.prepare(sql)?;
    for seq in done {
        one(finish.execute(params![s.seq, seq])?)?;
    }
    Ok(())
}

// First process every expired or released lease. Reset later deliveries only
// after the whole group has been counted, including simultaneous expirations.
pub(super) fn replay(tx: &Transaction<'_>, s: &Subscription, failed: &[i64]) -> Result<()> {
    if !s.ordered || failed.is_empty() {
        return Ok(());
    }
    let mut first = BTreeMap::new();
    let mut lookup =
        tx.prepare("SELECT ordering FROM gcp_pubsub_messages WHERE topic=? AND seq=?")?;
    for &seq in failed {
        let key: String = lookup.query_row(params![s.topic, seq], |r| r.get(0))?;
        if !key.is_empty() {
            let earliest = first.entry(key).or_insert(seq);
            *earliest = seq.min(*earliest);
        }
    }
    let mut reset = tx.prepare(
        "UPDATE gcp_pubsub_deliveries SET state='ready',due=0,lease=''
        WHERE subscription=? AND message>? AND state IN ('leased','held')
        AND message IN (SELECT seq FROM gcp_pubsub_messages WHERE topic=? AND ordering=?)",
    )?;
    for (key, seq) in first {
        reset.execute(params![s.seq, seq, s.topic, key])?;
    }
    Ok(())
}
