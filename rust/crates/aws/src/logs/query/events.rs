use super::*;

pub(super) fn read(tx: &Transaction<'_>, now: i64, region: &str, input: &Input) -> Result<Value> {
    let group = &input.log_group_name;
    let stream = &input.log_stream_name;
    let (start, end) = (input.start_time, input.end_time);
    let limit = rules::events(group, stream, start, end, input.limit).map_err(Error::invalid)?;
    let generation: String = tx
        .query_row(
            "SELECT generation FROM aws_logs_streams WHERE region=? AND group_name=? AND name=?",
            (region, group, stream),
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(missing)?;
    let page = Page::new(
        tx,
        now,
        &input.next_token,
        ("events", region, group, stream, start, end),
    )?;
    let mut c = page.cursor.clone();
    let forward = if input.next_token.is_empty() {
        c.generation = generation;
        (c.timestamp, c.id) = if input.start_from_head {
            rules::HEAD
        } else {
            rules::TAIL
        };
        input.start_from_head
    } else {
        rules::forward(
            c.generation == generation,
            &c.direction,
            input.start_from_head,
        )
        .map_err(Error::invalid)?
    };
    let (op, order) = if forward { (">", "ASC") } else { ("<", "DESC") };
    let sql = format!(
        "SELECT id,timestamp,ingested,message FROM aws_logs_events
 WHERE region=?1 AND group_name=?2 AND stream_name=?3
 AND (?4 IS NULL OR timestamp>=?4) AND (?5 IS NULL OR timestamp<?5)
 AND (timestamp,id) {op} (?6,?7) ORDER BY timestamp {order},id {order} LIMIT ?8"
    );
    let mut stmt = tx.prepare(&sql)?;
    let mut rows = stmt.query(params![
        region,
        group,
        stream,
        start,
        end,
        c.timestamp,
        c.id,
        limit
    ])?;
    let mut events = Vec::new();
    let mut budget = rules::EVENT_BYTES;
    let mut f = c.clone();
    let mut b = c;
    f.direction = "f".into();
    b.direction = "b".into();
    while let Some(row) = rows.next()? {
        let id: i64 = row.get(0)?;
        let timestamp: i64 = row.get(1)?;
        let ingested: i64 = row.get(2)?;
        let message: String = row.get(3)?;
        let Some(left) = rules::remaining(budget, message.len()) else {
            break;
        };
        budget = left;
        if forward || events.is_empty() {
            (f.timestamp, f.id) = (timestamp, id)
        }
        if !forward || events.is_empty() {
            (b.timestamp, b.id) = (timestamp, id)
        }
        events.push(json!({"timestamp":timestamp,"ingestionTime":ingested,"message":message}));
    }
    if !forward {
        events.reverse()
    }
    // Keep an exhausted token byte-for-byte. Reversing direction includes
    // the boundary event, even when a page ended at a timestamp tie.
    let empty = events.is_empty();
    if empty {
        if forward {
            (b.timestamp, b.id) = rules::TAIL
        } else {
            (f.timestamp, f.id) = rules::HEAD
        }
    }
    Ok(
        json!({"events":events,"nextForwardToken":page.sign(f,!empty||!forward),"nextBackwardToken":page.sign(b,!empty||forward)}),
    )
}
