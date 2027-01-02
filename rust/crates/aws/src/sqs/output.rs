use super::*;
use base64::{
    Engine, alphabet,
    engine::{
        DecodePaddingMode,
        general_purpose::{GeneralPurpose, GeneralPurposeConfig},
    },
};
use std::collections::BTreeMap;
pub(super) fn list(
    db: &Connection,
    region: &str,
    q: &Form,
    url: impl Fn(&str) -> String,
) -> Result<String> {
    const RAW: GeneralPurpose = GeneralPurpose::new(
        &alphabet::URL_SAFE,
        GeneralPurposeConfig::new()
            .with_encode_padding(false)
            .with_decode_padding_mode(DecodePaddingMode::RequireNone)
            .with_decode_allow_trailing_bits(true),
    );
    let queues = store::list(db, region, &q.prefix)?;
    let limit = q.limit.unwrap_or(1000);
    if !(1..=1000).contains(&limit) {
        return Err(invalid("MaxResults must be 1–1000."));
    }
    let prefix = format!("{region}|ListQueues|{}|", q.prefix);
    let cursor = if q.token.is_empty() {
        Vec::new()
    } else {
        RAW.decode(q.token.replace(['\n', '\r'], ""))
            .ok()
            .and_then(|decoded| decoded.strip_prefix(prefix.as_bytes()).map(<[u8]>::to_vec))
            .ok_or_else(|| invalid("Invalid pagination token for this request."))?
    };
    let mut out = Vec::new();
    let mut last = "";
    for queue in &queues {
        if queue.name.as_bytes() <= cursor.as_slice() {
            continue;
        }
        if out.len() == limit as usize {
            return Ok(encode(
                &json!({"QueueUrls":out,"NextToken":RAW.encode(format!("{prefix}{last}"))}),
            ));
        }
        out.push(url(&queue.name));
        last = &queue.name;
    }
    Ok(encode(&json!({"QueueUrls":out})))
}
pub(super) fn attributes(
    q: &store::Queue,
    (visible, hidden): (i64, i64),
    names: &[String],
) -> Result<String> {
    let mut all = BTreeMap::from([
        ("QueueArn", rules::arn(&q.region, &q.name)),
        ("CreatedTimestamp", (q.created as i64).to_string()),
        ("VisibilityTimeout", q.visibility_timeout.to_string()),
        ("DelaySeconds", q.delay_seconds.to_string()),
        ("MessageRetentionPeriod", q.retention_seconds.to_string()),
        ("ApproximateNumberOfMessages", visible.to_string()),
        ("ApproximateNumberOfMessagesNotVisible", hidden.to_string()),
    ]);
    if !q.redrive.dead_letter_queue.is_empty() {
        all.insert("RedrivePolicy",encode(&json!({"deadLetterTargetArn":rules::arn(&q.region,&q.redrive.dead_letter_queue),"maxReceiveCount":q.redrive.max_receive_count})));
    }
    if names.is_empty() {
        return Err(Error(
            "InvalidAttributeName",
            "AttributeNames is required; use All for every supported attribute.".into(),
        ));
    }
    for k in names {
        if !matches!(k.as_str(), "All" | "RedrivePolicy") && !all.contains_key(k.as_str()) {
            return Err(unsupported(k));
        }
    }
    all.retain(|k, _| names.iter().any(|n| n == "All" || n == k));
    Ok(encode(&json!({"Attributes":all})))
}
pub(super) fn messages(messages: Vec<store::Message>, names: &[String]) -> String {
    // Go's outer map uses sorted keys, while each value in the attribute
    // map uses the declared field order of SQSMessageAttribute.
    #[derive(serde::Serialize)]
    #[serde(rename_all = "PascalCase")]
    struct Received {
        attributes: Value,
        body: String,
        #[serde(rename = "MD5OfBody")]
        md5: String,
        #[serde(skip_serializing_if = "store::Attributes::is_empty")]
        message_attributes: store::Attributes,
        message_id: String,
        receipt_handle: String,
    }
    let mut out = Vec::new();
    for m in messages {
        let sent = ((m.sent * 1000.0) as i64).to_string();
        let mut attrs = m.attributes.unwrap_or_default();
        attrs.retain(|name, _| rules::filters(names, name));
        out.push(Received{
         attributes:json!({"SenderId":"000000000000","SentTimestamp":sent,"ApproximateReceiveCount":m.receive_count.to_string(),"ApproximateFirstReceiveTimestamp":sent}),
         body:m.body,md5:m.md5_of_body,message_attributes:attrs,message_id:m.id,receipt_handle:m.receipt_handle
        });
    }
    encode(&BTreeMap::from([("Messages", out)]))
}
