//! Messages of AWS IoT Core: how one enters the simulator, the `Publish`
//! operation of iot-data and the retained messages.
use super::{
    BY_TOKEN, answer, fields, flag,
    message::{self, MAX_PAYLOAD, Message},
    millis,
    mqtt::Broker,
    named, not_found, number, object, paged, refuse,
    rules::queue::{self, Here},
    words,
};
use base64::{Engine as _, engine::general_purpose::STANDARD};
use http::Request;
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use std::sync::Arc;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation::{begin, commit},
    project::Projection,
    raw::Raw,
    references::Result,
    store::write::{exactly_one, next_seq},
    value::Canonical,
};

// Choices of the simulator, far below the documented 500,000 messages.
/// The retained messages of a Region.
const RETAINED: i64 = 1000;
/// The bytes of all retained payloads.
const RETAINED_BYTES: i64 = 32 << 20;

pub(crate) const HOOKS: &[Attachment] = &[
    ("iot-data.Publish.check", Hook::Check(check)),
    ("iot-data.Publish.handle", Hook::Handle(publish)),
    ("iot-data.GetRetainedMessage.handle", Hook::Handle(get)),
    ("iot-data.ListRetainedMessages.handle", Hook::Handle(list)),
];

/// Who sends or reads messages: the caller of an operation or an MQTT client.
/// It is made while the one lock of the database is held, so that a retained
/// message and its delivery have the same order for every subscriber.
pub struct Caller<'a> {
    /// Carries the cancellation of an HTTP request.
    pub request: &'a Request<Vec<u8>>,
    pub db: &'a Connection,
    pub here: Here<'a>,
    /// Decides one action on one ARN.
    pub permit: &'a mut dyn FnMut(&str, &str) -> Checked,
    pub broker: Option<&'a Broker>,
}

impl Caller<'_> {
    pub(super) fn arn(&self, kind: &str, name: &str) -> String {
        let Here {
            region, account, ..
        } = self.here;
        format!("arn:aws:iot:{region}:{account}:{kind}/{name}")
    }

    /// Check a message and the permission to publish it.
    pub(super) fn may_publish(&mut self, message: &Message) -> Checked {
        let topic = self.arn("topic", &message.topic);
        let ingested = Some(message)
            .filter(|message| !message.retain)
            .and_then(|message| message::ingest(&message.topic));
        match ingested {
            Some((_, "")) => {}
            Some((_, rest)) => message::name(rest)?,
            None => message::name(&message.topic)?,
        }
        if message.payload.len() > MAX_PAYLOAD {
            return Err(refuse("A message payload holds at most 128 KB."));
        }
        (self.permit)("iot:Publish", &topic)?;
        if message.retain {
            (self.permit)("iot:RetainPublish", &topic)?;
        }
        Ok(())
    }

    /// The one way a message enters the simulator, from the operation, an MQTT
    /// client or a Will: it is authorized, kept when it is retained, and handed
    /// to the rules that it triggers and to every subscriber of the Region.
    pub(super) fn publish(&mut self, message: Message) -> Result<()> {
        self.may_publish(&message)?;
        let message = message.ingested();
        let here = self.here;
        let meant = message.retain || !message.rule.is_empty();
        if meant || !queue::triggered(self.db, here.region, &message)?.is_empty() {
            let tx = begin(self.request, self.db)?;
            if message.retain {
                retain(&tx, here, &message)?;
            }
            queue::trigger(&tx, here, &message)?;
            commit(self.request, tx)?;
        }
        if let Some(broker) = self.broker.filter(|_| message.rule.is_empty()) {
            broker.deliver(here.region, &message);
        }
        Ok(())
    }
}

/// Replace the retained message of a topic, which keeps its place in the list.
/// An empty payload deletes it.
fn retain(tx: &Transaction<'_>, here: Here<'_>, message: &Message) -> Result<()> {
    let at = [here.region, &message.topic];
    if message.payload.is_empty() {
        tx.execute(
            "DELETE FROM aws_iot_retained WHERE region=? AND topic=?",
            at,
        )?;
        return Ok(());
    }
    let (count, used): (i64, i64) = tx.query_row(
        "SELECT COALESCE(sum(region=?1),0), COALESCE(sum(length(payload)),0)
        FROM aws_iot_retained WHERE region<>?1 OR topic<>?2",
        at,
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?;
    if count >= RETAINED || used + message.payload.len() as i64 > RETAINED_BYTES {
        return Err(fault("limit", "ThrottlingException", "The simulator keeps at most 1000 retained messages per Region and 32 MiB of their payloads; delete some with an empty retained message.").into());
    }
    let seq = next_seq(tx)?;
    Ok(exactly_one(tx.execute(
        "INSERT INTO aws_iot_retained(region,topic,payload,qos,updated,seq) VALUES(?,?,?,?,?,?)
        ON CONFLICT(region,topic) DO UPDATE SET payload=excluded.payload,qos=excluded.qos,updated=excluded.updated",
        params![
            here.region,
            message.topic,
            message.payload,
            message.qos,
            millis(here.now),
            seq
        ],
    ))?)
}

/// The retained message of a topic and when it was last changed.
pub(super) fn retained(
    db: &Connection,
    region: &str,
    topic: &str,
) -> rusqlite::Result<Option<(Message, i64)>> {
    db.query_row(
        "SELECT payload,qos,updated FROM aws_iot_retained WHERE region=? AND topic=?",
        [region, topic],
        |row| {
            let message = Message {
                topic: topic.into(),
                payload: row.get(0)?,
                qos: row.get(1)?,
                retain: true,
                ..Message::default()
            };
            Ok((message, row.get(2)?))
        },
    )
    .optional()
}

/// Refuse the properties that a subscriber of MQTT 3.1.1 could not receive.
fn check(input: &mut Fields) -> Checked {
    let unknown = [
        "contentType",
        "correlationData",
        "messageExpiry",
        "payloadFormatIndicator",
        "responseTopic",
        "userProperties",
    ];
    match unknown.iter().find(|member| input.contains_key(**member)) {
        Some(member) => Err(refuse(format!(
            "{member} is an MQTT 5 property; the simulator serves MQTT 3.1.1."
        ))),
        None => Ok(()),
    }
}

fn publish(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let payload = match input.get("payload") {
        Some(Canonical::Blob(bytes)) => bytes.clone(),
        _ => Vec::new(),
    };
    let message = Message {
        topic: text(q.input, "topic").into(),
        payload,
        qos: u8::from(number(q.input, "qos") == Some(1)),
        retain: flag(q.input, "retain"),
        ..Message::default()
    };
    let auth = &mut *q.auth;
    let mut caller = Caller {
        request: q.call.request,
        db: q.db,
        here: Here {
            region: &q.call.region,
            account: q.env.account,
            now: q.env.now,
        },
        permit: &mut |action, resource| auth.action(action, resource),
        broker: q
            .call
            .request
            .extensions()
            .get::<Arc<Broker>>()
            .map(Arc::as_ref),
    };
    caller.publish(message)?;
    Ok(Fields::new())
}

fn get(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let topic = text(q.input, "topic");
    message::name(topic)?;
    let arn = named(q, "topic", topic);
    q.auth.authorize(&arn)?;
    let (message, updated) = retained(q.db, &q.call.region, topic)?
        .ok_or_else(|| not_found("The topic has no retained message."))?;
    let out = fields([
        ("topic", words(topic)),
        ("payload", words(STANDARD.encode(message.payload))),
        ("qos", Raw::Number(message.qos.to_string())),
        ("lastModifiedTime", Raw::Number(updated.to_string())),
    ]);
    answer(q, out)
}

fn list(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    q.auth.authorize("*")?;
    let mut read = q.db.prepare(
        "SELECT seq,topic,length(payload),qos,updated FROM aws_iot_retained WHERE region=? ORDER BY seq",
    )?;
    let items = read
        .query_map([&q.call.region], |row| {
            let size = |at| row.get::<_, i64>(at).map(|n| Raw::Number(n.to_string()));
            let item = object([
                ("topic", words(row.get::<_, String>(1)?)),
                ("payloadSize", size(2)?),
                ("qos", size(3)?),
                ("lastModifiedTime", size(4)?),
            ]);
            Ok((row.get(0)?, item))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    paged(q, items, "", true, &BY_TOKEN, "retainedTopics")
}
