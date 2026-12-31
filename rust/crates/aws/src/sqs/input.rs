use super::*;
use crate::parameters::wire::{Fields, normalize};
use serde::Deserialize;
use serde_json::value::RawValue;
use std::collections::BTreeMap;
use store::{Attribute, Attributes, Entry, Queue, Redrive};

fn allowed(op: &str) -> Result<&'static [&'static str]> {
    Ok(match op {
        "CreateQueue" => &["QueueName", "Attributes"],
        "ListQueues" => &["QueueNamePrefix", "MaxResults", "NextToken"],
        "GetQueueUrl" => &["QueueName"],
        "DeleteQueue" => &["QueueUrl"],
        "SendMessage" => &[
            "QueueUrl",
            "MessageBody",
            "DelaySeconds",
            "MessageAttributes",
        ],
        "ReceiveMessage" => &[
            "QueueUrl",
            "MaxNumberOfMessages",
            "VisibilityTimeout",
            "WaitTimeSeconds",
            "MessageAttributeNames",
            "MessageSystemAttributeNames",
        ],
        "DeleteMessage" => &["QueueUrl", "ReceiptHandle"],
        "DeleteMessageBatch" => &["QueueUrl", "Entries"],
        "ChangeMessageVisibility" => &["QueueUrl", "ReceiptHandle", "VisibilityTimeout"],
        "GetQueueAttributes" => &["QueueUrl", "AttributeNames"],
        _ => {
            return Err(Error(
                "UnknownOperationException",
                "This SQS operation is not implemented.".into(),
            ));
        }
    })
}
#[derive(Default, Debug)]
pub(super) struct Form {
    pub queue_name: String,
    pub queue_url: String,
    pub prefix: String,
    pub attributes: BTreeMap<String, String>,
    pub names: Vec<String>,
    pub body: String,
    pub delay: Option<i64>,
    pub attrs: Attributes,
    pub max: Option<i64>,
    pub visibility: Option<i64>,
    pub wait: i64,
    pub limit: Option<i64>,
    pub token: String,
    pub receipt: String,
    pub entries: Vec<Entry>,
    pub message_names: Vec<String>,
}
fn wrong() -> Error {
    invalid("Invalid request field type.")
}
fn typed<'a, T: Deserialize<'a>>(v: &'a RawValue) -> Result<T> {
    serde_json::from_str(v.get()).map_err(|_| wrong())
}
fn integer(v: &RawValue) -> Result<i64> {
    v.get().parse().map_err(|_| wrong())
}
fn batch_fields<'a>(data: &'a [u8], keys: &[&str]) -> Result<BTreeMap<String, &'a RawValue>> {
    let bad =
        || invalid("Expected an unambiguous batch request object with supported, non-null fields.");
    let Fields(pairs) = serde_json::from_slice(data).map_err(|_| bad())?;
    let mut out = BTreeMap::new();
    for (k, v) in pairs {
        if v.get() == "null" || !keys.contains(&k.as_str()) || out.insert(k, v).is_some() {
            return Err(bad());
        }
    }
    Ok(out)
}
fn batch(data: &[u8]) -> Result<Form> {
    let raw = batch_fields(data, &["QueueUrl", "Entries"])?;
    let queue_url = raw
        .get("QueueUrl")
        .and_then(|v| typed::<String>(v).ok())
        .filter(|s| rules::name(rules::from_url(s)))
        .ok_or_else(|| invalid("QueueUrl must identify a supported Standard queue."))?;
    let rows = raw
        .get("Entries")
        .and_then(|v| typed::<Vec<&RawValue>>(v).ok())
        .ok_or_else(|| invalid("Entries is required and must be an array."))?;
    let mut entries = Vec::new();
    for row in rows {
        let fields = batch_fields(row.get().as_bytes(), &["Id", "ReceiptHandle"])?;
        let mut entry = Entry::default();
        if let Some(v) = fields.get("Id") {
            entry.id = typed(v).map_err(|_| invalid("Entry Id must be a valid JSON string."))?
        }
        if let Some(v) = fields.get("ReceiptHandle") {
            entry.receipt_handle =
                typed(v).map_err(|_| invalid("ReceiptHandle must be a valid JSON string."))?
        }
        entries.push(entry)
    }
    validate_entries(&entries)?;
    Ok(Form {
        queue_url,
        entries,
        ..Default::default()
    })
}
fn attrs(v: &RawValue) -> Result<Attributes> {
    let Fields(items) = typed(v)?;
    let mut out = Attributes::new();
    for (k, value) in items {
        let mut a = Attribute::default();
        if value.get() != "null" {
            let Fields(fields) = typed(value)?;
            for (key, field) in fields {
                match key.to_ascii_lowercase().as_str() {
                    "datatype" => {
                        if field.get() != "null" {
                            a.data_type = typed(field)?
                        }
                    }
                    "stringvalue" => a.string_value = typed(field)?,
                    "binaryvalue" => a.binary_value = typed(field)?,
                    _ => return Err(wrong()),
                }
            }
        }
        out.insert(k, a);
    }
    Ok(out)
}
fn strings(v: &RawValue) -> Result<Vec<String>> {
    Ok(typed::<Vec<Option<String>>>(v)?
        .into_iter()
        .map(Option::unwrap_or_default)
        .collect())
}
pub(super) fn parse(op: &str, data: &[u8]) -> Result<Form> {
    let keys = allowed(op)?;
    if data.len() > rules::REQUEST_LIMIT {
        return Err(invalid("SQS requests are limited to 320 KiB."));
    }
    if op == "DeleteMessageBatch" {
        return batch(data);
    }
    let normalized = normalize(data);
    let Fields(fields) = serde_json::from_slice(&normalized)
        .map_err(|_| invalid("Expected one JSON request object."))?;
    let raw: BTreeMap<_, _> = fields.iter().map(|(k, v)| (k.as_str(), *v)).collect();
    for (k, v) in &raw {
        if v.get() == "null" {
            return Err(invalid("Request fields cannot be null."));
        }
        if !keys.contains(k) {
            return Err(invalid(&format!("Unsupported request field: {k}")));
        }
    }
    if raw.contains_key("MessageBody") && normalized.as_ref() != data {
        let original = serde_json::from_slice::<Fields<'_>>(data)
            .ok()
            .and_then(|fs| fs.0.into_iter().rev().find(|(k, _)| k == "MessageBody"));
        if original
            .is_none_or(|(_, v)| normalize(v.get().as_bytes()).as_ref() != v.get().as_bytes())
        {
            return Err(invalid(
                "MessageBody must encode Unicode without invalid UTF-8 or unpaired surrogates.",
            ));
        }
    }
    let mut q = Form::default();
    for (k, v) in fields {
        if v.get() == "null" {
            continue;
        }
        match k.as_str() {
            "QueueName" => q.queue_name = typed(v)?,
            "QueueUrl" => q.queue_url = typed(v)?,
            "QueueNamePrefix" => q.prefix = typed(v)?,
            "Attributes" => q.attributes.extend(
                typed::<BTreeMap<String, Option<String>>>(v)?
                    .into_iter()
                    .map(|(k, v)| (k, v.unwrap_or_default())),
            ),
            "AttributeNames" => q.names = strings(v)?,
            "MessageBody" => q.body = typed(v)?,
            "DelaySeconds" => q.delay = Some(integer(v)?),
            "MessageAttributes" => q.attrs.extend(attrs(v)?),
            "MaxNumberOfMessages" => q.max = Some(integer(v)?),
            "VisibilityTimeout" => q.visibility = Some(integer(v)?),
            "WaitTimeSeconds" => q.wait = integer(v)?,
            "MaxResults" => q.limit = Some(integer(v)?),
            "NextToken" => q.token = typed(v)?,
            "ReceiptHandle" => q.receipt = typed(v)?,
            "MessageAttributeNames" => q.message_names = strings(v)?,
            "MessageSystemAttributeNames" => {
                strings(v)?;
            }
            _ => return Err(wrong()),
        }
    }
    Ok(q)
}
fn redrive(region: &str, text: &str) -> Result<Redrive> {
    let refuse = |s: &str| Error("InvalidAttributeValue", format!("RedrivePolicy: {s}"));
    let malformed = || refuse("use one JSON object with deadLetterTargetArn and maxReceiveCount.");
    let mut arn = String::new();
    let mut count = Value::Null;
    if text.trim() != "null" {
        let Fields(fields) = serde_json::from_str(text).map_err(|_| malformed())?;
        for (k, v) in fields {
            match k.to_ascii_lowercase().as_str() {
                "deadlettertargetarn" => {
                    if v.get() != "null" {
                        arn = typed(v).map_err(|_| malformed())?
                    }
                }
                "maxreceivecount" => count = typed(v).map_err(|_| malformed())?,
                _ => return Err(malformed()),
            }
        }
    }
    let queue = arn
        .strip_prefix(&rules::arn(region, ""))
        .filter(|s| rules::name(s))
        .ok_or_else(|| {
            refuse("deadLetterTargetArn must name a Standard queue of this Region and account.")
        })?;
    let n = match count {
        Value::Null => Some(10),
        Value::Number(n) => n.as_f64().filter(|v| v.fract() == 0.0).map(|v| v as i64),
        Value::String(n) => n.parse().ok(),
        _ => None,
    }
    .filter(|n| (1..=1000).contains(n))
    .ok_or_else(|| refuse("maxReceiveCount must be an integer from 1 to 1000."))?;
    Ok(Redrive {
        dead_letter_queue: queue.into(),
        max_receive_count: n,
    })
}
pub(super) fn queue(region: &str, q: &Form) -> Result<Queue> {
    if q.queue_name.ends_with(".fifo") {
        return Err(invalid("FIFO queues are not simulated."));
    }
    if !rules::name(&q.queue_name) {
        return Err(invalid(
            "Use a queue name of 1–80 letters, digits, hyphens or underscores.",
        ));
    }
    let mut queue = Queue {
        name: q.queue_name.clone(),
        visibility_timeout: 30,
        retention_seconds: 345600,
        ..Default::default()
    };
    for (k, v) in &q.attributes {
        if k == "RedrivePolicy" {
            queue.redrive = redrive(region, v)?;
            continue;
        }
        let n = v.parse::<i64>().map_err(|_| {
            Error(
                "InvalidAttributeValue",
                format!("Attribute {k} must be an integer string."),
            )
        })?;
        let (field, min, max) = match k.as_str() {
            "VisibilityTimeout" => (&mut queue.visibility_timeout, 0, 43200),
            "DelaySeconds" => (&mut queue.delay_seconds, 0, 900),
            "MessageRetentionPeriod" => (&mut queue.retention_seconds, 60, 1209600),
            _ => return Err(unsupported(k)),
        };
        if !(min..=max).contains(&n) {
            return Err(Error(
                "InvalidAttributeValue",
                format!("{k} must be {min}–{max} seconds."),
            ));
        }
        *field = n;
    }
    Ok(queue)
}
pub(super) fn validate_attrs(attrs: &Attributes) -> Result<()> {
    use base64::{
        Engine, alphabet,
        engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig},
    };
    const BINARY: GeneralPurpose = GeneralPurpose::new(
        &alphabet::STANDARD,
        GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
    );
    for (name, a) in attrs {
        if name.is_empty() || name.len() > 256 {
            return Err(invalid("Invalid message attribute name."));
        }
        match a.data_type.split('.').next().unwrap_or_default() {
            "String" | "Number" => {
                if a.string_value.is_none() || a.binary_value.is_some() {
                    return Err(invalid(&format!(
                        "Message attribute {name} requires a StringValue."
                    )));
                }
            }
            "Binary" => {
                let text = a
                    .binary_value
                    .as_ref()
                    .filter(|_| a.string_value.is_none())
                    .ok_or_else(|| {
                        invalid(&format!("Message attribute {name} requires a BinaryValue."))
                    })?;
                if BINARY.decode(text.replace(['\r', '\n'], "")).is_err() {
                    return Err(invalid(&format!(
                        "Message attribute {name} has an invalid base64 BinaryValue."
                    )));
                }
            }
            _ => {
                return Err(invalid(&format!(
                    "Unsupported message attribute data type for {name}: {}",
                    a.data_type
                )));
            }
        }
    }
    if attrs.len() > 10 {
        return Err(invalid("A message can have at most 10 attributes."));
    }
    Ok(())
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn batch_requires_exact_fields_before_authorization() {
        for body in [
            br#"{"QueueUrl":"A","Entries":[],"QueueUrl":"B"}"#.as_slice(),
            br#"{"QueueUrl":"A","Entries":[{"Id":"X","id":"Y","ReceiptHandle":"R"}]}"#,
            br#"{"QueueUrl":"A","Entries":[{"Id":"X","ReceiptHandle":null}]}"#,
        ] {
            assert_eq!(
                parse("DeleteMessageBatch", body).unwrap_err().1,
                "Expected an unambiguous batch request object with supported, non-null fields."
            );
        }
        let q=parse("DeleteMessageBatch",br#"{"QueueUrl":"A","Entries":[{"Id":"X","ReceiptHandle":"R"},{"Id":"Y","ReceiptHandle":"R"}]}"#).unwrap();
        assert_eq!(q.entries.len(), 2)
    }
    #[test]
    fn reject_broken_body_without_rewriting_a_literal_escape() {
        assert_eq!(
            parse("SendMessage", br#"{"MessageBody":"\uD800"}"#)
                .unwrap_err()
                .1,
            "MessageBody must encode Unicode without invalid UTF-8 or unpaired surrogates."
        );
        assert_eq!(
            parse("SendMessage", br#"{"MessageBody":"\\uD800"}"#)
                .unwrap()
                .body,
            r"\uD800"
        );
        assert_eq!(
            parse("SendMessage", br#"{"MessageBody":"\uD83D\uDE00"}"#)
                .unwrap()
                .body,
            "😀"
        );
    }
    #[test]
    fn dead_letter_target_is_local() {
        let policy = r#"{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:000000000000:archive"}"#;
        assert_eq!(redrive("us-east-1", policy).unwrap().max_receive_count, 10);
        assert_eq!(
            redrive("us-west-2", policy).unwrap_err().0,
            "InvalidAttributeValue"
        );
    }
}
