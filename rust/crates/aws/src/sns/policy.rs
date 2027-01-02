//! Policy generation identifies the lifetime of a topic, even if its name
//! and ARN are reused later. Editing an existing policy retains the stamp.
use super::*;
use crate::unique::Unique;
use rusqlite::{OptionalExtension, params};
use serde::de::DeserializeSeed;

fn decision(text: &str, arn: &str, publisher: &str) -> Option<bool> {
    if text.is_empty() || text.len() > 8192 {
        return None;
    }
    let mut decoder = serde_json::Deserializer::from_str(text);
    Unique::<32>(0).deserialize(&mut decoder).ok()?;
    let policy: rules::Policy = serde_json::from_str(text).ok()?;
    policy.allows(arn, publisher)
}
/// The Standard topic on which a service of this process publishes.
pub(crate) fn topic(tx: &Transaction<'_>, arn: &str) -> Result<store::Topic> {
    let topic = store::get_topic(tx, arn)?;
    if topic.fifo {
        return Err(invalid("Notification policies require a Standard topic."));
    }
    Ok(topic)
}
fn standard(tx: &Transaction<'_>, arn: &str) -> Result<()> {
    topic(tx, arn).map(drop)
}
pub fn grant(tx: &Transaction<'_>, arn: &str, publisher: &str) -> Result<(i64, bool)> {
    standard(tx, arn)?;
    let row: Option<(i64, String)> = tx
        .query_row(
            "SELECT generation,policy FROM aws_sns_notification_policies WHERE topic_arn=?",
            [arn],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    let Some((generation, text)) = row else {
        return Ok((0, false));
    };
    let allowed = decision(&text, arn, publisher)
        .filter(|_| generation > 0)
        .ok_or_else(internal)?;
    Ok((generation, allowed))
}
pub(super) fn set(tx: &Transaction<'_>, arn: &str, text: &str) -> Result<()> {
    decision(text, arn, rules::NOTIFICATIONS).ok_or_else(|| {
        invalid(
            "Policy must contain only supported notification service statements for this topic.",
        )
    })?;
    standard(tx, arn)?;
    let current: Option<i64> = tx
        .query_row(
            "SELECT generation FROM aws_sns_notification_policies WHERE topic_arn=?",
            [arn],
            |r| r.get(0),
        )
        .optional()?;
    let generation = if let Some(n) = current {
        if tx.execute(
            "UPDATE aws_sns_notification_policies SET policy=? WHERE generation=? AND topic_arn=?",
            params![text, n, arn],
        )? != 1
        {
            return Err(internal());
        }
        n
    } else {
        tx.query_row("INSERT INTO aws_sns_notification_policies(topic_arn,policy) VALUES(?,?) RETURNING generation",[arn,text],|r|r.get(0))?
    };
    let count:i64=tx.query_row("SELECT count(*) FROM aws_sns_notification_policies p JOIN aws_sns_topics t ON t.arn=p.topic_arn WHERE t.fifo=0 AND p.topic_arn=? AND p.generation=? AND p.policy=?",params![arn,generation,text],|r|r.get(0))?;
    if count != 1 {
        return Err(internal());
    }
    Ok(())
}
pub(super) fn attributes(tx: &Transaction<'_>, arn: &str, region: &str) -> Result<String> {
    let (display,fifo,subs,policy):(String,bool,i64,Option<String>)=tx.query_row("SELECT t.display_name,t.fifo,(SELECT count(*) FROM aws_sns_subscriptions s WHERE s.topic_arn=t.arn),p.policy FROM aws_sns_topics t LEFT JOIN aws_sns_notification_policies p ON t.arn=p.topic_arn WHERE t.arn=? AND t.region=?",[arn,region],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?,r.get(3)?))).optional()?.ok_or_else(missing)?;
    let subs = subs.to_string();
    let mut entries = vec![
        ("TopicArn", arn),
        ("Owner", "000000000000"),
        ("DisplayName", &display),
        ("SubscriptionsConfirmed", &subs),
        ("SubscriptionsPending", "0"),
        ("SubscriptionsDeleted", "0"),
    ];
    if fifo {
        entries.push(("FifoTopic", "true"))
    }
    if let Some(text) = policy.as_deref() {
        if fifo || decision(text, arn, rules::NOTIFICATIONS).is_none() {
            return Err(internal());
        }
        entries.push(("Policy", text));
    }
    Ok(super::attributes(&entries))
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn service_and_resource_scoped_deny_wins() {
        let arn = "arn:aws:sns:us-east-1:000000000000:demo";
        let statement = serde_json::json!({"Sid":"grant","Effect":"Allow","Principal":{"Service":[rules::NOTIFICATIONS]},"Action":["sns:Publish"],"Resource":arn});
        let mut doc = serde_json::json!({"Version":"2012-10-17","Statement":[statement]});
        assert_eq!(
            decision(&doc.to_string(), arn, rules::NOTIFICATIONS),
            Some(true)
        );
        assert_eq!(
            decision(&doc.to_string(), arn, "sms-voice.amazonaws.com"),
            Some(false)
        );
        let mut other = statement;
        other["Effect"] = "Deny".into();
        doc["Statement"].as_array_mut().unwrap().push(other);
        assert_eq!(decision(&doc.to_string(), arn, rules::NOTIFICATIONS), None);
        doc["Statement"][1]["Sid"] = "deny".into();
        assert_eq!(
            decision(&doc.to_string(), arn, rules::NOTIFICATIONS),
            Some(false)
        );
    }
}
