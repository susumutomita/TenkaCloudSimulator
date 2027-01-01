//! The control packets of MQTT 3.1.1.
use super::{End, MAX_PACKET, Message};

pub(super) const CONNECT: u8 = 1;
pub(super) const CONNACK: u8 = 2;
pub(super) const PUBLISH: u8 = 3;
pub(super) const PUBACK: u8 = 4;
pub(super) const SUBSCRIBE: u8 = 8;
pub(super) const SUBACK: u8 = 9;
pub(super) const UNSUBSCRIBE: u8 = 10;
pub(super) const UNSUBACK: u8 = 11;
pub(super) const PINGREQ: u8 = 12;
pub(super) const PINGRESP: u8 = 13;
pub(super) const DISCONNECT: u8 = 14;

/// The return code of a filter that was not granted.
pub(super) const FAILURE: u8 = 0x80;

pub struct Packet {
    kind: u8,
    flags: u8,
    pub(super) body: Vec<u8>,
}

impl Packet {
    pub fn new(first: u8, body: Vec<u8>) -> Self {
        Self {
            kind: first >> 4,
            flags: first & 15,
            body,
        }
    }

    pub(super) fn head(&self) -> (u8, u8) {
        (self.kind, self.flags)
    }
}

/// The size of a body, once `digits` hold all of it.
pub fn size(digits: &[u8]) -> Result<Option<usize>, End> {
    match digits.last() {
        None => return Ok(None),
        Some(last) if last & 128 != 0 => {
            return if digits.len() < 4 {
                Ok(None)
            } else {
                Err(End::MALFORMED)
            };
        }
        Some(_) => {}
    }
    let size = digits
        .iter()
        .rev()
        .fold(0, |size, digit| size << 7 | usize::from(digit & 127));
    if size > MAX_PACKET {
        return Err(End::LONG_PACKET);
    }
    Ok(Some(size))
}

pub(super) fn encode(kind: u8, flags: u8, body: &[u8]) -> Vec<u8> {
    let mut packet = vec![kind << 4 | flags];
    let mut size = body.len();
    loop {
        let digit = (size & 127) as u8;
        size >>= 7;
        if size == 0 {
            packet.push(digit);
            break;
        }
        packet.push(digit | 128);
    }
    packet.extend_from_slice(body);
    packet
}

pub(super) fn published(message: &Message, id: u16) -> Vec<u8> {
    let topic = message.topic.as_bytes();
    let mut body = Vec::with_capacity(topic.len() + message.payload.len() + 4);
    body.extend_from_slice(&(topic.len() as u16).to_be_bytes());
    body.extend_from_slice(topic);
    if message.qos > 0 {
        body.extend_from_slice(&id.to_be_bytes());
    }
    body.extend_from_slice(&message.payload);
    encode(PUBLISH, message.qos << 1 | u8::from(message.retain), &body)
}

/// The fields of a body. Reading past its end, or a text that is no text, sets
/// `bad` and yields nothing.
pub(super) struct Fields<'a> {
    rest: &'a [u8],
    pub bad: bool,
}

impl<'a> Fields<'a> {
    pub fn new(rest: &'a [u8]) -> Self {
        Self { rest, bad: false }
    }

    pub fn is_empty(&self) -> bool {
        self.rest.is_empty()
    }

    /// What follows the fields that were read.
    pub fn rest(&self) -> &'a [u8] {
        self.rest
    }

    fn take(&mut self, count: usize) -> &'a [u8] {
        let (taken, rest) = self.rest.split_at_checked(count).unwrap_or_else(|| {
            self.bad = true;
            (&[], &[])
        });
        self.rest = rest;
        taken
    }

    pub fn byte(&mut self) -> u8 {
        self.take(1).first().copied().unwrap_or_default()
    }

    pub fn number(&mut self) -> u16 {
        self.take(2)
            .iter()
            .fold(0, |number, byte| number << 8 | u16::from(*byte))
    }

    pub fn bytes(&mut self) -> &'a [u8] {
        let count = self.number();
        self.take(count.into())
    }

    pub fn text(&mut self) -> &'a str {
        match std::str::from_utf8(self.bytes()) {
            Ok(text) if !text.contains('\0') => text,
            _ => {
                self.bad = true;
                ""
            }
        }
    }
}
