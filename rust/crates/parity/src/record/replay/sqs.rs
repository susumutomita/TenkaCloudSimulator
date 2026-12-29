//! SQS generated values. Bind message IDs and delivery-specific receipts
//! through redelivery and database handoff. Only rewrite their exact fields.
mod fault;
mod sns;
use super::{Exchange, request};
use anyhow::{Context, Result, ensure};
pub(super) use fault::Restart;
use serde_json::Value;
use std::collections::{BTreeMap, BTreeSet};
type Times = (f64, f64);

struct Stamp {
    date: Times,
    value: Option<(i64, i64)>,
}
impl Stamp {
    fn new(date: Times) -> Self {
        Self { date, value: None }
    }
    fn observe(&mut self, pair: (i64, i64), scale: i64) -> Result<()> {
        let (a, b) = pair;
        let (x, y) = self.date;
        ensure!(
            (a as f64 / scale as f64 - x).abs() <= 1.0
                && (b as f64 / scale as f64 - y).abs() <= 1.0,
            "SQS timestamp outside operation Date"
        );
        ensure!(
            *self.value.get_or_insert(pair) == pair,
            "SQS timestamp changed across requests"
        );
        Ok(())
    }
}
// Reserve positions when the SDK sends messages, not when a receive or
// SQLite snapshot first reveals their timestamps. Redeliveries revisit
// the original position. Both clocks may tie at millisecond precision.
#[derive(Default)]
struct Sends(Vec<Option<(i64, i64)>>);
impl Sends {
    fn reserve(&mut self) -> usize {
        let pos = self.0.len();
        self.0.push(None);
        pos
    }
    fn observe(&mut self, pos: usize, pair: (i64, i64)) -> Result<()> {
        let ordered = |(a, b): (i64, i64), (x, y): (i64, i64)| a <= x && b <= y;
        let before = self.0[..pos].iter().rev().flatten().next();
        let after = self.0[pos + 1..].iter().flatten().next();
        ensure!(
            before.is_none_or(|&prev| ordered(prev, pair))
                && after.is_none_or(|&next| ordered(pair, next)),
            "SQS send timestamps out of order"
        );
        ensure!(
            *self.0[pos].get_or_insert(pair) == pair,
            "SQS sent time changed"
        );
        Ok(())
    }
}
struct Message {
    id: String,
    sent: Stamp,
    send_position: Option<usize>,
    receipt: Option<String>,
}
impl Message {
    fn observe(&mut self, sends: &mut Sends, pair: (i64, i64)) -> Result<()> {
        self.sent.observe(pair, 1000)?;
        if let Some(pos) = self.send_position {
            sends.observe(pos, pair)?;
        }
        Ok(())
    }
}
struct Delivery {
    handle: String,
    date: Times,
    timeout: i64,
}
#[derive(Default)]
pub(super) struct Tracker {
    pub(super) sns: sns::Tracker,
    batch: usize,
    sends: Sends,
    created: BTreeMap<String, Stamp>,
    messages: BTreeMap<String, Message>,
    receipts: BTreeMap<String, Delivery>,
    seen: BTreeSet<String>,
}
fn field<'a>(value: &'a Value, name: &str) -> Result<&'a str> {
    value[name].as_str().context("missing SQS field")
}
fn generated(
    body: &mut String,
    name: &str,
    left: &Value,
    right: &Value,
) -> Result<(String, String)> {
    let a = field(left, name)?;
    let b = field(right, name)?;
    let pattern = format!(r#""{name}":"{a}""#);
    ensure!(body.contains(&pattern), "missing canonical SQS field");
    *body = body.replacen(&pattern, &format!(r#""{name}":"{b}""#), 1);
    Ok((a.to_owned(), b.to_owned()))
}
fn timestamp(body: &mut String, name: &str, left: &Value, right: &Value) -> Result<(i64, i64)> {
    let (a, b) = generated(body, name, left, right)?;
    let (x, y) = (a.parse::<i64>()?, b.parse::<i64>()?);
    ensure!(
        a == x.to_string() && b == y.to_string(),
        "noncanonical SQS timestamp"
    );
    Ok((x, y))
}
fn valid(id: &str, n: usize) -> bool {
    id.len() == n
        && id
            .bytes()
            .all(|c| c.is_ascii_digit() || matches!(c, b'a'..=b'f'))
        && id.bytes().any(|c| c != b'0')
}
fn real(cell: &Value) -> Result<f64> {
    let n = f64::from_bits(cell["real"].as_u64().context("missing SQS SQLite REAL")?);
    ensure!(
        n.is_finite() && n > 0. && (n * 1000.).round() / 1000. == n,
        "SQS SQLite clock is not in milliseconds"
    );
    Ok(n)
}
impl Tracker {
    pub(super) fn rebind(&self, body: &str) -> String {
        let mut out = body.to_owned();
        for (from, to) in &self.receipts {
            for sep in [":", ": "] {
                let prefix = format!(r#""ReceiptHandle"{sep}""#);
                out = out.replace(
                    &format!("{prefix}{from}\""),
                    &format!("{prefix}{}\"", to.handle),
                );
            }
        }
        out
    }
    pub(super) fn compare(
        &mut self,
        op: &str,
        e: &Exchange,
        left: &[u8],
        right: &[u8],
        date: Times,
    ) -> Result<String> {
        let mut body = std::str::from_utf8(left)?.to_owned();
        let a: Value = serde_json::from_slice(left)?;
        let b: Value = serde_json::from_slice(right)?;
        let input: Value = serde_json::from_str(request::text(&e.request.body)?)?;
        match op {
            "sqs:CreateQueue" => {
                let name = field(&input, "QueueName")?;
                self.created
                    .entry(name.to_owned())
                    .or_insert_with(|| Stamp::new(date));
            }
            "sqs:DeleteQueue" => {
                let name = field(&input, "QueueUrl")?
                    .rsplit('/')
                    .next()
                    .context("queue")?;
                self.created.remove(name);
            }
            "sqs:GetQueueAttributes" if a["Attributes"].get("CreatedTimestamp").is_some() => {
                let name = field(&input, "QueueUrl")?
                    .rsplit('/')
                    .next()
                    .context("queue")?;
                let pair = timestamp(
                    &mut body,
                    "CreatedTimestamp",
                    &a["Attributes"],
                    &b["Attributes"],
                )?;
                self.created
                    .get_mut(name)
                    .context("unseen queue")?
                    .observe(pair, 1)?;
            }
            "sqs:SendMessage" => {
                let (x, y) = generated(&mut body, "MessageId", &a, &b)?;
                ensure!(
                    valid(&x, 32)
                        && valid(&y, 32)
                        && self.seen.insert(y.clone())
                        && !self.messages.contains_key(&x),
                    "invalid or repeated SQS message ID"
                );
                self.messages.insert(
                    x,
                    Message {
                        id: y,
                        sent: Stamp::new(date),
                        send_position: Some(self.sends.reserve()),
                        receipt: None,
                    },
                );
            }
            "sqs:ReceiveMessage" if a.get("Messages").is_some() => {
                let timeout = input["VisibilityTimeout"]
                    .as_i64()
                    .context("explicit visibility required")?;
                let messages = a["Messages"].as_array().context("missing SQS messages")?;
                for (i, msg) in messages.iter().enumerate() {
                    let other = &b["Messages"][i];
                    let (x, y) = generated(&mut body, "MessageId", msg, other)?;
                    self.sns.verify_notification(&mut body, &x, msg, other)?;
                    let sent = self
                        .messages
                        .get_mut(&x)
                        .context("unknown received SQS message")?;
                    ensure!(sent.id == y, "different message received");
                    let (receipt, handle) = generated(&mut body, "ReceiptHandle", msg, other)?;
                    ensure!(
                        valid(&receipt, 64)
                            && valid(&handle, 64)
                            && self.seen.insert(handle.clone())
                            && !self.receipts.contains_key(&receipt),
                        "invalid or repeated SQS receipt"
                    );
                    sent.receipt = Some(receipt.clone());
                    self.receipts.insert(
                        receipt,
                        Delivery {
                            handle,
                            date,
                            timeout,
                        },
                    );
                    for name in ["SentTimestamp", "ApproximateFirstReceiveTimestamp"] {
                        let pair =
                            timestamp(&mut body, name, &msg["Attributes"], &other["Attributes"])?;
                        sent.observe(&mut self.sends, pair)?;
                    }
                }
            }
            "sqs:ChangeMessageVisibility" => {
                let delivery = self
                    .receipts
                    .get_mut(field(&input, "ReceiptHandle")?)
                    .context("unknown SQS receipt")?;
                delivery.date = date;
                delivery.timeout = input["VisibilityTimeout"]
                    .as_i64()
                    .context("missing visibility")?;
            }
            _ => (),
        }
        Ok(body)
    }
    pub(super) fn row(
        &mut self,
        table: &str,
        columns: &[String],
        a: &[Value],
        b: &[Value],
    ) -> Result<&'static [&'static str]> {
        match table {
            "aws_sqs_queues" => {
                ensure!(
                    columns
                        == [
                            "region",
                            "name",
                            "created",
                            "visibility_timeout",
                            "delay_seconds",
                            "retention_seconds"
                        ],
                    "unexpected SQS queue columns"
                );
                let name = field(&a[1], "text")?;
                let created = self
                    .created
                    .get_mut(name)
                    .context("unknown persisted queue")?;
                created.observe((real(&a[2])? as i64, real(&b[2])? as i64), 1)?;
                Ok(&["created"])
            }
            name if name.starts_with("aws_sns_") => self.sns.row(table, columns, a, b),
            "aws_sqs_messages" => {
                ensure!(
                    columns
                        == [
                            "id",
                            "region",
                            "queue",
                            "body",
                            "attributes",
                            "sent",
                            "visible",
                            "receive_count",
                            "receipt"
                        ],
                    "unexpected SQS message columns"
                );
                if field(&a[8], "text")?.is_empty() && self.sns.published() {
                    return self.bind_notification(a, b);
                }
                let msg = self
                    .messages
                    .get_mut(field(&a[0], "text")?)
                    .context("unknown stored SQS message")?;
                ensure!(
                    field(&b[0], "text")? == msg.id,
                    "different persisted message"
                );
                let sent = (real(&a[5])?, real(&b[5])?);
                msg.observe(
                    &mut self.sends,
                    ((sent.0 * 1000.) as i64, (sent.1 * 1000.) as i64),
                )?;
                let key = field(&a[8], "text")?;
                let receipt = self
                    .receipts
                    .get(key)
                    .context("unknown persisted delivery")?;
                ensure!(
                    msg.receipt.as_deref() == Some(key) && field(&b[8], "text")? == receipt.handle,
                    "different persisted receipt"
                );
                let x = real(&a[6])? - receipt.timeout as f64;
                let y = real(&b[6])? - receipt.timeout as f64;
                ensure!(
                    x >= sent.0
                        && y >= sent.1
                        && (x - receipt.date.0).abs() <= 1.0
                        && (y - receipt.date.1).abs() <= 1.0,
                    "SQS visibility deadline outside delivery window"
                );
                Ok(&["id", "sent", "visible", "receipt"])
            }
            _ => Ok(&[]),
        }
    }
}

#[test]
fn delivery_clocks_and_opaque_handles_are_field_specific() {
    let mut stamp = Stamp::new((100., 200.));
    assert!(stamp.observe((100_002, 201_050), 1000).is_err());
    assert!(stamp.observe((100_002, 200_003), 1000).is_ok());
    assert!(stamp.observe((100_002, 200_004), 1000).is_err());
    let mut tracker = Tracker::default();
    tracker.receipts.insert(
        "old".into(),
        Delivery {
            handle: "new".into(),
            date: (100., 200.),
            timeout: 30,
        },
    );
    assert_eq!(
        tracker.rebind(r#"{"ReceiptHandle": "old", "MessageBody":"old"}"#),
        r#"{"ReceiptHandle": "new", "MessageBody":"old"}"#
    );
}

#[test]
fn send_order_survives_out_of_order_observation_and_redelivery() -> Result<()> {
    let mut sends = Sends::default();
    let first = sends.reserve();
    let second = sends.reserve();
    let third = sends.reserve();
    sends.observe(third, (100_500, 200_500))?;
    sends.observe(first, (100_100, 200_100))?;
    assert!(sends.observe(second, (100_200, 200_099)).is_err());
    assert!(sends.observe(second, (100_501, 200_200)).is_err());
    sends.observe(second, (100_100, 200_500))?;
    sends.observe(first, (100_100, 200_100))?;
    assert!(sends.observe(third, (100_501, 200_500)).is_err());
    Ok(())
}
