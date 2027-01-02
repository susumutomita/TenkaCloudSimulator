//! A read uses the caller's SQLite snapshot for both the generation fence and
//! the page, so a concurrent deletion cannot redirect a valid continuation.
use super::{Error, Input, Result};
use cursor::Page;
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_rules::logs::query as rules;

mod cursor;
mod events;
#[cfg(test)]
mod tests;

fn missing() -> Error {
    Error(
        "ResourceNotFoundException",
        "The log group or stream does not exist in this region.".into(),
    )
}
fn arn(region: &str, name: &str) -> String {
    format!("arn:aws:logs:{region}:000000000000:log-group:{name}")
}
pub(super) fn query(
    tx: &Transaction<'_>,
    now: i64,
    region: &str,
    op: &str,
    input: &Input,
) -> Result<Value> {
    if !tenka_sim_rules::aws::REGIONS.contains(&region) {
        return Err(Error::invalid("Unsupported simulator region."));
    }
    match op {
        "DescribeLogGroups" => groups(tx, now, region, input),
        "DescribeLogStreams" => streams(tx, now, region, input),
        "GetLogEvents" => events::read(tx, now, region, input),
        _ => Err(Error::internal()),
    }
}

fn groups(tx: &Transaction<'_>, now: i64, region: &str, input: &Input) -> Result<Value> {
    let limit = rules::limit(input.limit).map_err(Error::invalid)?;
    let prefix = &input.log_group_name_prefix;
    let page = Page::new(tx, now, &input.next_token, ("groups", region, prefix))?;
    let mut stmt=tx.prepare("SELECT g.name,g.created,
 COALESCE((SELECT sum(length(CAST(e.message AS BLOB))) FROM aws_logs_events e WHERE e.region=g.region AND e.group_name=g.name),0),
 COALESCE((SELECT r.days FROM aws_logs_retention r WHERE r.region=g.region AND r.name=g.name),0)
 FROM aws_logs_groups g WHERE g.region=?1 AND substr(g.name,1,length(?2))=?2 AND g.name>?3 ORDER BY g.name LIMIT ?4")?;
    let mut rows = stmt.query(params![region, prefix, page.cursor.name, limit as i64 + 1])?;
    let mut groups = Vec::new();
    let mut out = json!({});
    let mut cursor = page.cursor.clone();
    while let Some(row) = rows.next()? {
        let name: String = row.get(0)?;
        let created: i64 = row.get(1)?;
        let bytes: i64 = row.get(2)?;
        let days: i64 = row.get(3)?;
        if groups.len() == limit {
            out["nextToken"] = page.sign(cursor, true).into();
            break;
        }
        let arn = arn(region, &name);
        let mut v = json!({"logGroupName":name,"creationTime":created,"arn":format!("{arn}:*"),"logGroupArn":arn,"logGroupClass":"STANDARD","storedBytes":bytes,"metricFilterCount":0});
        if days != 0 {
            v["retentionInDays"] = days.into()
        }
        groups.push(v);
        cursor.name = name;
    }
    out["logGroups"] = Value::Array(groups);
    Ok(out)
}

struct Stream {
    name: String,
    created: i64,
    first: Option<i64>,
    last: Option<i64>,
    ingested: Option<i64>,
}
impl Stream {
    fn value(&self, group_arn: &str) -> Value {
        let mut value = json!({"logStreamName":self.name,"creationTime":self.created,"arn":format!("{group_arn}:log-stream:{}",self.name),"storedBytes":0});
        if let Some(first) = self.first {
            value["firstEventTimestamp"] = first.into();
            value["lastEventTimestamp"] = self.last.unwrap_or_default().into();
            value["lastIngestionTime"] = self.ingested.unwrap_or_default().into();
        }
        value
    }
}
fn streams(tx: &Transaction<'_>, now: i64, region: &str, input: &Input) -> Result<Value> {
    let group = &input.log_group_name;
    let prefix = &input.log_stream_name_prefix;
    let desc = input.descending;
    let (limit, order) =
        rules::streams(group, prefix, &input.order_by, input.limit).map_err(Error::invalid)?;
    let generation: String = tx
        .query_row(
            "SELECT generation FROM aws_logs_groups WHERE region=? AND name=?",
            (region, group),
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(missing)?;
    let page = Page::new(
        tx,
        now,
        &input.next_token,
        ("streams", region, group, prefix, order, desc),
    )?;
    let mut cursor = page.cursor.clone();
    if !input.next_token.is_empty() && cursor.generation != generation {
        return Err(Error::invalid(
            "Pagination token belongs to a deleted log group.",
        ));
    }
    cursor.generation = generation;
    let mut stmt=tx.prepare("SELECT s.name,s.created,min(e.timestamp),max(e.timestamp),max(e.ingested)
 FROM aws_logs_streams s LEFT JOIN aws_logs_events e ON e.region=s.region AND e.group_name=s.group_name AND e.stream_name=s.name
 WHERE s.region=?1 AND s.group_name=?2 AND substr(s.name,1,length(?3))=?3
 GROUP BY s.name,s.created ORDER BY s.name")?;
    let mut items = stmt
        .query_map((region, group, prefix), |r| {
            Ok(Stream {
                name: r.get(0)?,
                created: r.get(1)?,
                first: r.get(2)?,
                last: r.get(3)?,
                ingested: r.get(4)?,
            })
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let key = |stamp: i64| if order == "LastEventTime" { stamp } else { 0 };
    items.sort_by(|a, b| {
        (key(a.last.unwrap_or(-1)), &a.name).cmp(&(key(b.last.unwrap_or(-1)), &b.name))
    });
    if desc {
        items.reverse()
    }
    if !input.next_token.is_empty() {
        items.retain(|item| {
            let cmp = (key(item.last.unwrap_or(-1)), &item.name)
                .cmp(&(key(cursor.timestamp), &cursor.name));
            if desc { cmp.is_lt() } else { cmp.is_gt() }
        });
    }
    let mut out = json!({});
    if items.len() > limit {
        items.truncate(limit);
        let last = &items[limit - 1];
        cursor.name = last.name.clone();
        cursor.timestamp = last.last.unwrap_or(-1);
        out["nextToken"] = page.sign(cursor, true).into();
    }
    let arn = arn(region, group);
    out["logStreams"] = Value::Array(items.iter().map(|s| s.value(&arn)).collect());
    Ok(out)
}
