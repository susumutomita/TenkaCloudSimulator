//! SNS Query/XML and notification delivery to a persisted SQS queue.
use super::{Message, Stamp, Times, field, generated, real, valid};
use anyhow::{Context, Result, ensure};
use serde_json::Value;
use std::collections::{BTreeMap, BTreeSet};

struct Binding {
    other: String,
    stamp: Stamp,
}
#[derive(Default)]
pub(crate) struct Tracker {
    topics: BTreeMap<String, Stamp>,
    subscriptions: BTreeMap<String, Binding>,
    pub(crate) sequence: u64,
    messages: BTreeMap<String, Binding>,
    seen: BTreeSet<String>,
    notifications: BTreeMap<String, (String, String)>,
}

fn part<'a>(body: &'a str, tag: &str) -> Result<&'a str> {
    body.split_once(&format!("<{tag}>"))
        .and_then(|(_, s)| s.split_once(&format!("</{tag}>")))
        .map(|(s, _)| s)
        .context("missing SNS XML field")
}

impl Tracker {
    pub(super) fn published(&self) -> bool {
        !self.messages.is_empty()
    }
    pub(crate) fn rebind(&self, body: &str) -> String {
        let mut out = body.to_owned();
        for (arn, binding) in &self.subscriptions {
            let key = |value: &str| format!("SubscriptionArn={}", value.replace(':', "%3A"));
            out = out.replace(&key(arn), &key(&binding.other));
        }
        out
    }
    pub(crate) fn xml(
        &mut self,
        op: &str,
        status: u16,
        left: &[u8],
        right: &[u8],
        date: Times,
    ) -> Result<String> {
        let (a, b) = (std::str::from_utf8(left)?, std::str::from_utf8(right)?);
        // RequestId is a per-process sequence, compared literally even on errors.
        let seq = part(a, "RequestId")?
            .strip_prefix("sns-local-")
            .context("SNS request ID")?;
        self.sequence += 1;
        ensure!(
            valid(seq, 16) && u64::from_str_radix(seq, 16)? == self.sequence,
            "invalid SNS request sequence"
        );
        if status == 200 {
            match op {
                "sns:CreateTopic" => {
                    self.topics
                        .entry(part(a, "TopicArn")?.into())
                        .or_insert_with(|| Stamp::new(date));
                }
                "sns:Subscribe" => {
                    let (x, y) = (part(a, "SubscriptionArn")?, part(b, "SubscriptionArn")?);
                    let (topic, id) = x.rsplit_once(':').context("SNS subscription")?;
                    let (other, new) = y.rsplit_once(':').context("SNS subscription")?;
                    ensure!(
                        self.topics.contains_key(topic)
                            && topic == other
                            && valid(id, 32)
                            && valid(new, 32),
                        "unexpected SNS subscription ARN"
                    );
                    if let Some(old) = self.subscriptions.get(x) {
                        ensure!(old.other == y, "SNS subscription changed on retry");
                    } else {
                        ensure!(self.seen.insert(new.into()), "reused SNS subscription");
                        self.subscriptions.insert(
                            x.into(),
                            Binding {
                                other: y.into(),
                                stamp: Stamp::new(date),
                            },
                        );
                    }
                }
                "sns:Publish" => {
                    let (x, y) = (part(a, "MessageId")?, part(b, "MessageId")?);
                    ensure!(
                        valid(x, 32)
                            && valid(y, 32)
                            && self.seen.insert(y.into())
                            && !self.messages.contains_key(x),
                        "invalid or repeated SNS message"
                    );
                    self.messages.insert(
                        x.into(),
                        Binding {
                            other: y.into(),
                            stamp: Stamp::new(date),
                        },
                    );
                    return Ok(a.replacen(
                        &format!("<MessageId>{x}</MessageId>"),
                        &format!("<MessageId>{y}</MessageId>"),
                        1,
                    ));
                }
                _ => (),
            }
        }
        let mut out = a.to_owned();
        for (arn, binding) in &self.subscriptions {
            for tag in ["<SubscriptionArn>", "<key>SubscriptionArn</key><value>"] {
                out = out.replace(&format!("{tag}{arn}<"), &format!("{tag}{}<", binding.other));
            }
        }
        Ok(out)
    }

    pub(super) fn row(
        &mut self,
        table: &str,
        columns: &[String],
        a: &[Value],
        b: &[Value],
    ) -> Result<&'static [&'static str]> {
        let observed = |i: usize| -> Result<(i64, i64)> {
            Ok((
                (real(&a[i])? * 1000.).round() as i64,
                (real(&b[i])? * 1000.).round() as i64,
            ))
        };
        let key = |i: usize| field(&a[i], "text");
        let other = |i: usize| field(&b[i], "text");
        match table {
            "aws_sns_topics" => {
                ensure!(
                    columns == ["region", "name", "arn", "display_name", "fifo", "created"],
                    "SNS topic columns"
                );
                self.topics
                    .get_mut(key(2)?)
                    .context("unknown stored topic")?
                    .observe(observed(5)?, 1000)?;
                Ok(&["created"])
            }
            "aws_sns_subscriptions" => {
                ensure!(
                    columns == ["arn", "topic_arn", "protocol", "endpoint", "created"],
                    "SNS subscription columns"
                );
                let sub = self
                    .subscriptions
                    .get_mut(key(0)?)
                    .context("unknown stored subscription")?;
                ensure!(sub.other == other(0)?, "changed stored subscription");
                sub.stamp.observe(observed(4)?, 1000)?;
                Ok(&["arn", "created"])
            }
            "aws_sns_messages" => {
                ensure!(
                    columns == ["id", "topic_arn", "message", "subject", "published"],
                    "SNS message columns"
                );
                let msg = self
                    .messages
                    .get_mut(key(0)?)
                    .context("unknown stored SNS message")?;
                ensure!(msg.other == other(0)?, "changed stored SNS message");
                msg.stamp.observe(observed(4)?, 1000)?;
                Ok(&["id", "published"])
            }
            "aws_sns_deliveries" => {
                ensure!(
                    columns == ["message_id", "subscription_arn"],
                    "SNS delivery columns"
                );
                ensure!(
                    self.messages
                        .get(key(0)?)
                        .context("unknown delivered message")?
                        .other
                        == other(0)?
                        && self
                            .subscriptions
                            .get(key(1)?)
                            .context("unknown delivery subscription")?
                            .other
                            == other(1)?,
                    "changed SNS delivery links"
                );
                Ok(&["message_id", "subscription_arn"])
            }
            _ => Ok(&[]),
        }
    }
}

fn millis(s: &str) -> Result<i64> {
    ensure!(
        s.len() == 24 && s.as_bytes()[10] == b'T' && s.as_bytes()[19] == b'.' && s.ends_with('Z'),
        "expected UTC milliseconds"
    );
    let time = time::OffsetDateTime::parse(s, &time::format_description::well_known::Rfc3339)?;
    Ok((time.unix_timestamp_nanos() / 1_000_000).try_into()?)
}

impl super::Tracker {
    pub(super) fn bind_notification(
        &mut self,
        a: &[Value],
        b: &[Value],
    ) -> Result<&'static [&'static str]> {
        let (x, y) = (field(&a[0], "text")?, field(&b[0], "text")?);
        let (left, right) = (field(&a[3], "text")?, field(&b[3], "text")?);
        let first: Value = serde_json::from_str(left)?;
        let second: Value = serde_json::from_str(right)?;
        let (old, new) = (field(&first, "MessageId")?, field(&second, "MessageId")?);
        let msg = self
            .sns
            .messages
            .get(old)
            .context("notification without publication")?;
        ensure!(
            msg.other == new
                && valid(x, 32)
                && valid(y, 32)
                && x != old
                && y != new
                && self.seen.insert(y.into())
                && !self.messages.contains_key(x),
            "invalid SQS delivery ID"
        );
        let published = msg.stamp.value.context("missing stored publication")?;
        let (start, end) = (field(&first, "Timestamp")?, field(&second, "Timestamp")?);
        let expected = left
            .replacen(
                &format!(r#""MessageId":"{old}""#),
                &format!(r#""MessageId":"{new}""#),
                1,
            )
            .replacen(
                &format!(r#""Timestamp":"{start}""#),
                &format!(r#""Timestamp":"{end}""#),
                1,
            );
        ensure!(expected == right, "notification payload changed");
        let mut sent = Stamp::new(msg.stamp.date);
        let (sa, sb) = (real(&a[5])?, real(&b[5])?);
        sent.observe(((sa * 1000.) as i64, (sb * 1000.) as i64), 1000)?;
        for (stamp, base, at) in [(start, published.0, sa), (end, published.1, sb)] {
            let ms = millis(stamp)?;
            ensure!(
                base <= ms && ms <= (at * 1000.).round() as i64,
                "notification clock not between publication and enqueue"
            );
        }
        for row in [a, b] {
            ensure!(
                row[5] == row[6] && row[7]["integer"] == 0 && field(&row[8], "text")?.is_empty(),
                "expected undelivered zero-delay SQS message"
            );
        }
        self.messages.insert(
            x.into(),
            Message {
                id: y.into(),
                sent,
                // SNS fanout has no SendMessage call. Its publication,
                // notification and enqueue times are checked above.
                send_position: None,
                receipt: None,
            },
        );
        self.sns
            .notifications
            .insert(x.into(), (left.into(), right.into()));
        Ok(&["id", "body", "sent", "visible"])
    }
}
impl Tracker {
    pub(super) fn verify_notification(
        &self,
        body: &mut String,
        id: &str,
        msg: &Value,
        other: &Value,
    ) -> Result<()> {
        use md5::{Digest, Md5};
        if let Some((a, b)) = self.notifications.get(id) {
            let (x, y) = generated(body, "MD5OfBody", msg, other)?;
            for (stored, received, digest) in [(a, msg, x), (b, other, y)] {
                ensure!(
                    field(received, "Body")? == stored
                        && format!("{:x}", Md5::digest(stored.as_bytes())) == digest,
                    "notification or its MD5 changed on receipt"
                );
            }
            let json_field = |s: &str| format!(r#""Body":{}"#, Value::String(s.to_owned()));
            *body = body.replacen(&json_field(a), &json_field(b), 1);
        }
        Ok(())
    }
}

#[test]
fn notification_requires_canonical_utc_milliseconds() {
    assert_eq!(millis("2026-01-01T00:00:00.123Z").unwrap(), 1767225600123);
    for value in [
        "2026-01-01t00:00:00.123Z",
        "2026-01-01T00:00:00.123z",
        "2026-01-01T00:00:00.12Z",
        "2026-01-01T00:00:00.123+00:00",
    ] {
        assert!(millis(value).is_err());
    }
}
