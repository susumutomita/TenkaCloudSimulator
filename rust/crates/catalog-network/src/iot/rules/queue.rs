//! The messages that wait for a rule, from the transaction that accepts each
//! until the one that runs the actions of the rule, and the records of those.
use crate::iot::message::{self, Message};
use http::StatusCode;
use rusqlite::{Connection, Transaction, params};
use serde_json::json;
use tenka_sim_aws_catalog::{
    control::{Body, Control, Desk, Stop, members, refused},
    raw::Raw,
    value::stamp,
};
use time::OffsetDateTime;

// Choices of the simulator.
/// The messages that wait for a rule, and the bytes of their payloads.
const WAITING: (i64, i64) = (1000, 32 << 20);
/// The records that are kept per Region.
const HISTORY: i64 = 1000;
/// The bytes of the resource and of the detail of a record.
const RECORD: usize = 512;

/// What a message meets on its way: the Region, the account and the time.
#[derive(Clone, Copy)]
pub(crate) struct Here<'a> {
    pub region: &'a str,
    pub account: &'a str,
    pub now: OffsetDateTime,
}

/// The enabled rules that a message triggers: the one it is sent to, whose
/// FROM does not count, or else those whose topic filter matches.
pub(crate) fn triggered(
    db: &Connection,
    region: &str,
    message: &Message,
) -> rusqlite::Result<Vec<String>> {
    let mut rules = db.prepare(
        "SELECT arn, COALESCE(json_extract(document,'$.topicPattern'),'') FROM aws_catalog_resources
        WHERE service='iot' AND region=? AND kind='topicRule' AND parent=''
        AND NOT json_extract(document,'$.ruleDisabled') AND ? IN ('', name) ORDER BY seq",
    )?;
    let mut found = Vec::new();
    let rows = rules.query_map([region, &message.rule], |row| {
        Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?))
    })?;
    for row in rows {
        let (arn, filter) = row?;
        let meant = !message.rule.is_empty();
        if meant || !filter.is_empty() && message::matches(&filter, &message.topic) {
            found.push(arn);
        }
    }
    Ok(found)
}

/// Let a message wait for every rule that it triggers. The answer is why a
/// rule that it should reach does not take it, which is also recorded.
pub(crate) fn trigger(
    tx: &Transaction<'_>,
    here: Here<'_>,
    message: &Message,
) -> rusqlite::Result<Option<String>> {
    let rules = triggered(tx, here.region, message)?;
    let miss = |rule: &str, reason: String| {
        let record = Record {
            rule,
            topic: &message.topic,
            status: "FAILED",
            detail: &reason,
            ..Record::default()
        };
        record.keep(tx, here)?;
        Ok(Some(reason))
    };
    if !message.rule.is_empty() && rules.is_empty() {
        let Here {
            region, account, ..
        } = here;
        let name = &message.rule;
        return miss(
            &format!("arn:aws:iot:{region}:{account}:rule/{name}"),
            format!("RuleNotFound: The rule {name} does not exist or is disabled."),
        );
    }
    let (mut waiting, mut held): (i64, i64) = tx.query_row(
        "SELECT count(*), COALESCE(sum(length(payload)),0) FROM aws_iot_rule_messages",
        [],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?;
    let mut missed = None;
    for rule in rules {
        waiting += 1;
        held += message.payload.len() as i64;
        if waiting > WAITING.0 || held > WAITING.1 {
            let reason =
                "RuleMessageThrottled: Too many messages wait for the rules of the simulator.";
            missed = miss(&rule, reason.into())?;
            continue;
        }
        tx.execute(
            "INSERT INTO aws_iot_rule_messages(rule, region, topic, payload, client, hops) VALUES(?,?,?,?,?,?)",
            params![
                rule,
                here.region,
                message.topic,
                message.payload,
                message.client,
                message.hops
            ],
        )?;
    }
    Ok(missed)
}

/// What an action did, or why a message led to none.
#[derive(Clone, Copy, Default)]
pub(super) struct Record<'a> {
    pub rule: &'a str,
    pub topic: &'a str,
    pub trace: &'a str,
    pub action: &'a str,
    pub resource: &'a str,
    pub status: &'a str,
    pub detail: &'a str,
}

impl Record<'_> {
    /// Keep the record and forget the oldest ones of the Region.
    pub fn keep(&self, tx: &Transaction<'_>, here: Here<'_>) -> rusqlite::Result<()> {
        tx.execute(
            "INSERT INTO aws_iot_rule_actions(region, rule, topic, trace, action, resource, status, detail, at) VALUES(?,?,?,?,?,?,?,?,?)",
            params![
                here.region,
                cut(self.rule),
                self.topic,
                self.trace,
                self.action,
                cut(self.resource),
                self.status,
                cut(self.detail),
                stamp::format(here.now)
            ],
        )?;
        tx.execute(
            "DELETE FROM aws_iot_rule_actions WHERE region=?1 AND seq <= COALESCE((SELECT seq
            FROM aws_iot_rule_actions WHERE region=?1 ORDER BY seq DESC LIMIT 1 OFFSET ?2), 0)",
            params![here.region, HISTORY],
        )?;
        Ok(())
    }
}

/// A text of a record can hold what a template took from a message.
fn cut(text: &str) -> String {
    if text.len() <= RECORD {
        return text.into();
    }
    let mut end = RECORD;
    while !text.is_char_boundary(end) {
        end -= 1;
    }
    format!("{}…", &text[..end])
}

pub(crate) const ACTIONS: Control = Control {
    path: "/_simulator/v1/iot/rule-actions",
    limit: 4 << 10,
    example: r#"{"region":"us-east-1"}"#,
    serve: actions,
};

/// The newest records of a Region, newest first.
fn actions(desk: &mut Desk<'_>, body: &Body<'_>) -> Result<Vec<u8>, Stop> {
    let region = body.read(|value| {
        let members = members(value, &["region"])?;
        match members.get("region") {
            None => Some(String::new()),
            Some(Raw::String(region)) => Some(region.clone()),
            Some(_) => None,
        }
    })?;
    if !desk.regions.contains(&region) {
        return Err(refused(
            StatusCode::BAD_REQUEST,
            "region must be a Region that the simulator serves.",
        ));
    }
    let mut query = desk.db.prepare(
        "SELECT seq, rule, topic, trace, action, resource, status, detail, at
        FROM aws_iot_rule_actions WHERE region=? ORDER BY seq DESC LIMIT 100",
    )?;
    let text = |row: &rusqlite::Row<'_>, i| row.get::<_, String>(i);
    let found = query.query_map([&region], |row| {
        Ok(json!({
            "sequence": row.get::<_, i64>(0)?,
            "ruleArn": text(row, 1)?,
            "topic": text(row, 2)?,
            "traceId": text(row, 3)?,
            "action": text(row, 4)?,
            "resource": text(row, 5)?,
            "status": text(row, 6)?,
            "detail": text(row, 7)?,
            "at": text(row, 8)?,
        }))
    })?;
    let found = found.collect::<Result<Vec<_>, _>>()?;
    serde_json::to_vec(&json!({"actions": found})).map_err(|_| Stop::Internal)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_long_text_is_cut_between_characters() {
        assert_eq!(cut(&"a".repeat(RECORD)), "a".repeat(RECORD));
        let long = format!("{}é", "a".repeat(RECORD - 1));
        assert_eq!(cut(&long), format!("{}…", "a".repeat(RECORD - 1)));
    }
}
