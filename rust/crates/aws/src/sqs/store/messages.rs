use super::*;
use crate::parameters::wire::encode;
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig},
};
use md5::{Digest, Md5};
use std::collections::BTreeMap;
use tenka_sim_core::id::random_hex;

pub(crate) type Attributes = BTreeMap<String, Attribute>;
#[derive(Debug, Default, Clone, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Attribute {
    pub data_type: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub string_value: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub binary_value: Option<String>,
}
#[derive(Debug, Default, Clone, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Message {
    pub id: String,
    pub body: String,
    pub attributes: Option<Attributes>,
    pub sent: f64,
    pub receive_count: i64,
    pub receipt_handle: String,
    pub md5_of_body: String,
    pub md5_of_attributes: String,
}

const DECODE: GeneralPurpose = GeneralPurpose::new(
    &alphabet::STANDARD,
    GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
);
fn put(hash: &mut Md5, value: &[u8]) {
    hash.update((value.len() as u32).to_be_bytes());
    hash.update(value);
}
/// SQS protocol checksum. The length includes a custom type suffix and
/// binary attributes contribute their decoded bytes.
pub(crate) fn md5_of_message_attributes(attrs: &Attributes) -> Result<String> {
    let mut hash = Md5::new();
    for (key, a) in attrs {
        put(&mut hash, key.as_bytes());
        put(&mut hash, a.data_type.as_bytes());
        let kind = a.data_type.split('.').next().unwrap_or_default();
        match (kind, &a.string_value, &a.binary_value) {
            ("String" | "Number", Some(s), None) => {
                hash.update([1]);
                put(&mut hash, s.as_bytes());
            }
            ("Binary", None, Some(b)) => {
                let bytes = DECODE
                    .decode(b.replace(['\r', '\n'], ""))
                    .map_err(|_| internal())?;
                hash.update([2]);
                put(&mut hash, &bytes);
            }
            _ => return Err(internal()),
        }
    }
    Ok(format!("{:x}", hash.finalize()))
}
impl Message {
    fn checksums(mut self) -> Result<Self> {
        self.md5_of_body = format!("{:x}", Md5::digest(self.body.as_bytes()));
        if let Some(attrs) = self.attributes.as_ref().filter(|a| !a.is_empty()) {
            self.md5_of_attributes = md5_of_message_attributes(attrs)?;
        }
        Ok(self)
    }
}
pub(crate) fn send(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
    body: &str,
    attrs: Option<&Attributes>,
    delay: i64,
) -> Result<Message> {
    super::super::validate_body(body)?;
    if !(-1..=900).contains(&delay) {
        return Err(invalid(
            "DelaySeconds must be 0–900 or the internal default sentinel.",
        ));
    }
    let (q, time) = active(tx, host, region, name)?;
    let encoded = encode(&attrs);
    let (count, size): (i64, i64) = tx.query_row(
        "SELECT count(*), COALESCE(SUM(length(CAST(body AS BLOB)) +
        length(CAST(attributes AS BLOB))),0) FROM aws_sqs_messages",
        [],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if count >= 10000 || size > (64 << 20) - (body.len() + encoded.len()) as i64 {
        return Err(Error("SimulatorQuotaExceeded","Local SQS physical message or stored-payload budget exceeded; delete messages or queues before retrying.".into()));
    }
    let message = Message {
        id: random_hex::<16>(host).map_err(|_| internal())?,
        body: body.into(),
        attributes: attrs.cloned(),
        sent: time,
        ..Default::default()
    }
    .checksums()?;
    let delay = if delay < 0 { q.delay_seconds } else { delay };
    one(tx.execute(
        "INSERT INTO aws_sqs_messages VALUES(?,?,?,?,?,?,?,0,'')",
        params![
            message.id,
            region,
            name,
            body,
            encoded,
            time,
            time + delay as f64
        ],
    )?)?;
    Ok(message)
}

pub(crate) fn receive(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
    max: i64,
    visibility: i64,
) -> Result<Vec<Message>> {
    if !(1..=10).contains(&max) || !(0..=43200).contains(&visibility) {
        return Err(invalid(
            "Use 1–10 messages and a 0–43200 second visibility timeout.",
        ));
    }
    let (q, time) = active(tx, host, region, name)?;
    if q.redrive != Redrive::default() {
        tx.execute("UPDATE aws_sqs_messages SET queue=?1, visible=?2, receipt='' WHERE region=?3 AND queue=?4
            AND visible<=?2 AND receive_count>=?5 AND EXISTS(SELECT 1 FROM aws_sqs_queues d
            WHERE d.region=aws_sqs_messages.region AND d.name=?1)",
            params![q.redrive.dead_letter_queue,time,region,name,q.redrive.max_receive_count])?;
    }
    let mut picked = vec![];
    {
        let mut query = tx.prepare(
            "SELECT id,body,attributes,sent,receive_count FROM aws_sqs_messages
            WHERE region=? AND queue=? AND visible<=? ORDER BY sent,id LIMIT ?",
        )?;
        let mut rows = query.query(params![region, name, time, max])?;
        while let Some(r) = rows.next()? {
            let attrs: String = r.get(2)?;
            picked.push(Message {
                id: r.get(0)?,
                body: r.get(1)?,
                sent: r.get(3)?,
                receive_count: r.get::<_, i64>(4)?.wrapping_add(1),
                attributes: Some(
                    serde_json::from_str::<Option<Attributes>>(&attrs)
                        .map_err(|_| internal())?
                        .unwrap_or_default(),
                ),
                ..Default::default()
            });
        }
    }
    let mut out = vec![];
    for mut message in picked {
        let id = || random_hex::<16>(host).map_err(|_| internal());
        message.receipt_handle = id()? + &id()?;
        one(tx.execute(
            "UPDATE aws_sqs_messages SET visible=?,receive_count=receive_count+1,receipt=?
            WHERE region=? AND queue=? AND id=?",
            params![
                time + visibility as f64,
                message.receipt_handle,
                region,
                name,
                message.id
            ],
        )?)?;
        out.push(message.checksums()?);
    }
    Ok(out)
}

pub(super) fn invalid_receipt() -> Error {
    Error(
        "ReceiptHandleIsInvalid",
        "The input receipt handle is invalid.".into(),
    )
}
pub(crate) fn delete_message(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
    receipt: &str,
) -> Result<()> {
    active(tx, host, region, name)?;
    if tx.execute(
        "DELETE FROM aws_sqs_messages WHERE region=? AND queue=? AND receipt<>'' AND receipt=?",
        [region, name, receipt],
    )? != 1
    {
        return Err(invalid_receipt());
    }
    Ok(())
}
pub(crate) fn change_visibility(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
    receipt: &str,
    timeout: i64,
) -> Result<()> {
    if !(0..=43200).contains(&timeout) {
        return Err(invalid("VisibilityTimeout must be 0–43200 seconds."));
    }
    let (_, time) = active(tx, host, region, name)?;
    let until: f64 = tx
        .query_row(
            "SELECT visible FROM aws_sqs_messages
        WHERE region=? AND queue=? AND receipt<>'' AND receipt=?",
            [region, name, receipt],
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(invalid_receipt)?;
    if until <= time {
        return Err(Error(
            "MessageNotInflight",
            "The message is no longer in flight.".into(),
        ));
    }
    one(tx.execute(
        "UPDATE aws_sqs_messages SET visible=? WHERE region=? AND queue=? AND receipt=?",
        params![time + timeout as f64, region, name, receipt],
    )?)
}
