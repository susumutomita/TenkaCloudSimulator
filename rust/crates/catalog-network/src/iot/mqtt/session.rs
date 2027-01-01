//! What each packet of a client leads to. The caller holds the database and
//! has checked the credentials of the connection again.
use super::packet::{self, Fields, Packet};
use super::{Broker, Caller, Client, End, KEEP_ALIVE, MAX_CLIENT_ID, MAX_FILTERS, Message};
use crate::iot::{data, message};
use std::{borrow::Cow, sync::Arc, time::Duration};
use tenka_sim_aws_catalog::{references::Error, value::Failure};

/// A packet for the client, if any, and what comes after it.
pub struct Step {
    pub answer: Vec<u8>,
    pub then: Then,
}

pub enum Then {
    /// Read the next packet.
    Read,
    End(End),
    /// Send the retained messages of these filters with at most this QoS.
    Retained(Vec<(String, u8)>),
}

impl Step {
    fn answer(kind: u8, body: &[u8]) -> Self {
        Self {
            answer: packet::encode(kind, 0, body),
            then: Then::Read,
        }
    }

    fn silent() -> Self {
        Self {
            answer: Vec::new(),
            then: Then::Read,
        }
    }

    fn end(end: End) -> Self {
        Self {
            answer: Vec::new(),
            then: Then::End(end),
        }
    }

    /// The answer to a CONNECT that is refused with a return code.
    fn refuse(code: u8, reason: impl Into<Cow<'static, str>>) -> Self {
        Self {
            answer: packet::encode(packet::CONNACK, 0, &[0, code]),
            then: Then::End(End {
                reason: reason.into(),
                ..End::refused("")
            }),
        }
    }

    /// The answer to a CONNECT that is accepted.
    pub fn connected() -> Self {
        Self::answer(packet::CONNACK, &[0, 0])
    }
}

/// What the peer is told about a request that failed.
fn told(error: impl Into<Error>) -> End {
    match error.into() {
        Error::Modeled(Failure { fault, .. }) if fault.kind != "internal" => End {
            reason: fault.message.into(),
            ..End::refused("")
        },
        _ => End::STATE,
    }
}

fn denied(failure: &Failure) -> bool {
    failure.fault.kind == "denied"
}

/// The CONNECT of a client.
pub struct Connect {
    pub id: String,
    /// Published when the connection ends, unless the client disconnects.
    pub will: Option<Message>,
    keep: u16,
}

impl Connect {
    /// How long the client may send nothing.
    pub fn idle(&self) -> Duration {
        let keep = match self.keep {
            0 => *KEEP_ALIVE.end(),
            keep => keep.clamp(*KEEP_ALIVE.start(), *KEEP_ALIVE.end()),
        };
        Duration::from_secs(keep.into()) * 3 / 2
    }
}

/// Read the packet that opens an MQTT connection.
pub fn connect(packet: &Packet) -> Result<Connect, Step> {
    let malformed = || Step::end(End::MALFORMED);
    let mut f = Fields::new(&packet.body);
    let (name, level, flags, keep) = (f.text(), f.byte(), f.byte(), f.number());
    if packet.head() != (packet::CONNECT, 0) || f.bad || !matches!(name, "MQTT" | "MQIsdp") {
        return Err(malformed());
    }
    if name != "MQTT" || level != 4 {
        return Err(Step::refuse(1, "The simulator serves MQTT 3.1.1 only."));
    }
    let set = |bit: u8| flags & bit != 0;
    let (qos, retain, password, user) = (flags >> 3 & 3, set(32), set(64), set(128));
    let id = f.text().to_owned();
    let will = set(4).then(|| Message {
        client: id.clone(),
        topic: f.text().into(),
        payload: f.bytes().into(),
        qos,
        retain,
        ..Message::default()
    });
    // AWS SDKs send metrics as the user name. Neither field signs in a client
    // that signed its URL.
    if user {
        f.text();
    }
    if password {
        f.bytes();
    }
    let alone = will.is_none() && (qos != 0 || retain);
    if f.bad || !f.is_empty() || set(1) || alone || qos == 3 || password && !user {
        return Err(malformed());
    }
    if !set(2) {
        return Err(Step::end(End::refused(
            "Persistent sessions are not served; connect with a clean session.",
        )));
    }
    if qos == 2 {
        return Err(Step::end(End::SECOND));
    }
    if !(1..=MAX_CLIENT_ID).contains(&id.len()) {
        return Err(Step::refuse(2, "A client ID holds 1 to 128 bytes."));
    }
    Ok(Connect { id, will, keep })
}

/// Decide whether the client may connect and may have its Will published.
pub fn enter(caller: &mut Caller<'_>, connect: &Connect) -> Result<(), Step> {
    let arn = caller.arn("client", &connect.id);
    let allowed = (caller.permit)("iot:Connect", &arn).and_then(|()| match &connect.will {
        Some(will) => caller.may_publish(will),
        None => Ok(()),
    });
    allowed.map_err(|failure| {
        if denied(&failure) {
            Step::refuse(5, failure.fault.message)
        } else {
            Step::end(told(failure))
        }
    })
}

/// Answer a packet of a connected client.
pub fn receive(
    caller: &mut Caller<'_>,
    broker: &Broker,
    client: &Arc<Client>,
    id: &str,
    packet: &Packet,
) -> Result<Step, End> {
    let mut f = Fields::new(&packet.body);
    match packet.head() {
        (packet::PUBLISH, flags) => {
            let qos = flags >> 1 & 3;
            let topic = f.text().to_owned();
            let number = if qos > 0 { f.number() } else { 1 };
            if f.bad || number == 0 || qos == 3 || qos == 0 && flags & 8 != 0 {
                return Err(End::MALFORMED);
            }
            if qos == 2 {
                return Err(End::SECOND);
            }
            let message = Message {
                client: id.into(),
                topic,
                payload: f.rest().into(),
                qos,
                retain: flags & 1 != 0,
                ..Message::default()
            };
            caller.publish(message).map_err(told)?;
            Ok(if qos == 0 {
                Step::silent()
            } else {
                Step::answer(packet::PUBACK, &number.to_be_bytes())
            })
        }
        (packet::PUBACK, 0) if packet.body.len() == 2 => {
            client.acknowledged(f.number());
            Ok(Step::silent())
        }
        (packet::SUBSCRIBE, 2) => subscribe(caller, broker, client, f),
        (packet::UNSUBSCRIBE, 2) => {
            let number = f.number();
            let mut filters = vec![f.text()];
            while !f.is_empty() {
                filters.push(f.text());
            }
            if f.bad || number == 0 {
                return Err(End::MALFORMED);
            }
            for filter in filters {
                broker.unsubscribe(client, filter);
            }
            Ok(Step::answer(packet::UNSUBACK, &number.to_be_bytes()))
        }
        (packet::PINGREQ, 0) if f.is_empty() => Ok(Step::answer(packet::PINGRESP, &[])),
        (packet::DISCONNECT, 0) if f.is_empty() => Err(End::DISCONNECTED),
        _ => Err(End::MALFORMED),
    }
}

/// Answer each filter with the QoS that it is granted or with a failure.
fn subscribe(
    caller: &mut Caller<'_>,
    broker: &Broker,
    client: &Arc<Client>,
    mut f: Fields<'_>,
) -> Result<Step, End> {
    let number = f.number();
    let mut wanted = vec![(f.text(), f.byte())];
    while !f.is_empty() {
        wanted.push((f.text(), f.byte()));
    }
    if f.bad || number == 0 || wanted.iter().any(|(_, qos)| *qos > 2) {
        return Err(End::MALFORMED);
    }
    let few = wanted.len() <= MAX_FILTERS;
    let mut codes = number.to_be_bytes().to_vec();
    let mut granted = Vec::new();
    for (filter, qos) in wanted {
        let mut code = packet::FAILURE;
        if few && qos < 2 && message::filter(filter).is_ok() {
            let arn = caller.arn("topicfilter", filter);
            match (caller.permit)("iot:Subscribe", &arn) {
                Ok(()) if broker.subscribe(client, filter, qos) => {
                    code = qos;
                    granted.push((filter.to_owned(), qos));
                }
                Err(failure) if !denied(&failure) => return Err(told(failure)),
                _ => {}
            }
        }
        codes.push(code);
    }
    Ok(Step {
        then: Then::Retained(granted),
        ..Step::answer(packet::SUBACK, &codes)
    })
}

/// Queue the retained message of a topic that equals the filter. No topic holds
/// a wildcard, so a filter with one finds none, as AWS documents.
pub fn retained(caller: &Caller<'_>, client: &Client, filter: &str, qos: u8) -> Result<(), End> {
    let found = data::retained(caller.db, &client.region, filter).map_err(told)?;
    if let Some((mut message, _)) = found {
        message.qos = message.qos.min(qos);
        client.enqueue(message);
    }
    Ok(())
}

/// The packet of a message that waited for the client, or none when it may no
/// longer receive the message.
pub fn delivery(
    caller: &mut Caller<'_>,
    message: &Message,
    id: u16,
) -> Result<Option<Vec<u8>>, End> {
    let arn = caller.arn("topic", &message.topic);
    match (caller.permit)("iot:Receive", &arn) {
        Ok(()) => Ok(Some(packet::published(message, id))),
        Err(failure) if denied(&failure) => Ok(None),
        Err(failure) => Err(told(failure)),
    }
}

/// Publish the Will of a connection that ended. It can be refused like any
/// other message, and nobody is left to tell.
pub fn will(caller: &mut Caller<'_>, will: Message) {
    let _ = caller.publish(will);
}
