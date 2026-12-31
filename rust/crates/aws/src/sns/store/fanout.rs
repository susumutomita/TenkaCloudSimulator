//! Preflight every destination before publishing. Keep the queue snapshots
//! until all writes are finished so later failures roll back earlier sends.
use super::*;
use crate::{parameters::wire::encode, sqs::store as queues};
use std::collections::BTreeMap;
use time::{OffsetDateTime, macros::format_description};

fn queue(tx: &Transaction<'_>, topic: &Topic, endpoint: &str) -> Result<queues::Queue> {
    let prefix = format!("arn:aws:sqs:{}:000000000000:", topic.region);
    let name = endpoint
        .strip_prefix(&prefix)
        .filter(|s| {
            (1..=80).contains(&s.len())
                && s.bytes()
                    .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b'-'))
        })
        .ok_or_else(|| {
            invalid(
                "SQS endpoints must name a Standard queue in this region and simulator account.",
            )
        })?;
    queues::get(tx, &topic.region, name).map_err(|e| {
        if e.0 == "AWS.SimpleQueueService.NonExistentQueue" {
            Error(
                "NotFoundException",
                "Subscribed queue does not exist.".into(),
            )
        } else {
            internal()
        }
    })
}

pub(crate) fn subscribe_queue(
    tx: &Transaction<'_>,
    host: &dyn Host,
    topic: &Topic,
    endpoint: &str,
) -> Result<Subscription> {
    if require(tx, &topic.arn)? {
        return Err(invalid("Native SQS fanout supports Standard topics only."));
    }
    let saved = queue(tx, topic, endpoint)?;
    let sub = subscribe(tx, host, topic, "sqs", endpoint)?;
    checked(queue(tx, topic, endpoint)? == saved)?;
    Ok(sub)
}
fn envelope(
    host: &dyn Host,
    id: &str,
    topic: &Topic,
    message: &str,
    subject: &str,
) -> Result<String> {
    let timestamp = OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos())
        .map_err(|_| internal())?
        .format(format_description!(
            "[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:3]Z"
        ))
        .map_err(|_| internal())?;
    let mut map = BTreeMap::from([
        ("Type", "Notification"),
        ("MessageId", id),
        ("TopicArn", topic.arn.as_str()),
        ("Message", message),
        ("Timestamp", &timestamp),
    ]);
    if !subject.is_empty() {
        map.insert("Subject", subject);
    }
    Ok(encode(&map))
}

pub(crate) fn publish_queues(
    tx: &Transaction<'_>,
    host: &dyn Host,
    topic: &Topic,
    message: &str,
    subject: &str,
    authorize: &mut dyn FnMut(&str) -> Result<()>,
) -> Result<String> {
    let subscriptions = subscriptions::snapshot(tx, &topic.arn)?;
    let mut destinations = Vec::new();
    for sub in &subscriptions {
        if sub.protocol == "sqs" {
            authorize(&sub.endpoint)?;
            destinations.push((&sub.endpoint, queue(tx, topic, &sub.endpoint)?));
        }
    }
    let (id, n) = publish(tx, host, topic, message, subject)?;
    checked(n == subscriptions.len() as i64)?;
    let body = envelope(host, &id, topic, message, subject)?;
    let mut receipts = Vec::with_capacity(destinations.len());
    for (endpoint, q) in destinations {
        let sent = queues::send(tx, host, &topic.region, &q.name, &body, None, -1).map_err(
            |e| match e.0 {
                "InternalError" => internal(),
                "SimulatorQuotaExceeded" => limit("Local SQS fanout storage budget exceeded."),
                _ => invalid("Notification envelope exceeds the local SQS message constraints."),
            },
        )?;
        receipts.push((endpoint, q, sent))
    }
    for (endpoint, original, m) in receipts {
        let q = queue(tx, topic, endpoint)?;
        checked(q == original)?;
        expect_count(
            tx,
            1,
            "SELECT count(*) FROM aws_sqs_messages WHERE region=? AND queue=? AND id=? AND body=? AND attributes='null' AND sent=? AND visible=? AND receive_count=0 AND receipt=''",
            params![
                q.region,
                q.name,
                m.id,
                body,
                m.sent,
                m.sent + q.delay_seconds as f64
            ],
        )?;
    }
    publication::verify_message(tx, topic, &id, message, subject)?;
    expect_count(
        tx,
        n,
        "SELECT count(*) FROM aws_sns_subscriptions WHERE topic_arn=?",
        [&topic.arn],
    )?;
    expect_count(
        tx,
        n,
        "SELECT count(*) FROM aws_sns_deliveries WHERE message_id=?",
        [&id],
    )?;
    for sub in subscriptions {
        subscriptions::verify_subscription(tx, &sub)?;
        expect_count(
            tx,
            1,
            "SELECT count(*) FROM aws_sns_deliveries WHERE message_id=? AND subscription_arn=?",
            params![id, sub.arn],
        )?;
    }
    checked(matches!(require(tx, &topic.arn), Ok(false)))?;
    Ok(id)
}
