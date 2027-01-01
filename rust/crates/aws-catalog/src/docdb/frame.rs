//! DocumentDB wire framing. See MongoDB Wire Protocol, OP_MSG and OP_QUERY.
use super::{
    Error, Result,
    bson::{self, B, Doc},
};
use std::io::{self, Read, Write};

#[cfg(test)]
mod tests;

const MSG: i32 = 2013;
const QUERY: i32 = 2004;
const MAX_MESSAGE: usize = 4 << 20;

#[derive(Debug, Default)]
pub struct Message {
    pub id: i32,
    pub old: bool,
    pub silent: bool,
    pub size: usize,
    pub body: Doc,
}

#[derive(Debug)]
pub struct ProtocolError {
    pub message: Message,
    pub error: Error,
    pub fatal: bool,
}
impl std::fmt::Display for ProtocolError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.error.1)
    }
}
impl std::error::Error for ProtocolError {}
impl Message {
    fn failure(self, error: Error) -> io::Error {
        self.failed(error, true)
    }
    fn failed(self, error: Error, fatal: bool) -> io::Error {
        io::Error::new(
            io::ErrorKind::InvalidData,
            ProtocolError {
                message: self,
                error,
                fatal,
            },
        )
    }
}

fn corrupt() -> Error {
    Error(
        11603,
        "The message is not valid BSON of the types that Amazon DocumentDB supports.".into(),
    )
}
fn old_message() -> Error {
    Error(
        352,
        "OP_QUERY is served only for hello and isMaster.".into(),
    )
}
fn word(b: &[u8]) -> i32 {
    i32::from_le_bytes([b[0], b[1], b[2], b[3]])
}

// CRC-32C (Castagnoli), covering the header and every preceding body byte.
fn checksum(head: &[u8], body: &[u8]) -> u32 {
    let mut crc = !0u32;
    for &byte in head.iter().chain(body) {
        crc ^= u32::from(byte);
        for _ in 0..8 {
            crc = (crc >> 1) ^ (0x82f63b78 & 0u32.wrapping_sub(crc & 1));
        }
    }
    !crc
}

pub fn read(input: &mut impl Read) -> io::Result<Message> {
    read_with(input, true, |_| true)
}

pub fn read_with(
    input: &mut impl Read,
    signed: bool,
    holds: impl FnOnce(usize) -> bool,
) -> io::Result<Message> {
    packet(input, signed, holds)?.decode()
}

/// Keep BSON decoding separate so the server can wait for its turn without
/// holding a decoded message or blocking other clients on network reads.
pub struct Packet {
    message: Message,
    bytes: Vec<u8>,
    offset: usize,
}
pub fn packet(
    input: &mut impl Read,
    signed: bool,
    holds: impl FnOnce(usize) -> bool,
) -> io::Result<Packet> {
    let mut head = [0; 16];
    input.read_exact(&mut head)?;
    let size = packet_size(&head, signed, holds)?;
    let mut bytes = vec![0; size];
    input.read_exact(&mut bytes)?;
    packet_from(head, bytes, signed)
}

fn header(head: &[u8; 16], signed: bool) -> io::Result<Message> {
    let op = word(&head[12..]);
    let mut m = Message {
        id: word(&head[4..]),
        old: op == QUERY,
        ..Message::default()
    };
    let max = if signed { MAX_MESSAGE } else { 16 << 10 };
    let size = usize::try_from(word(head))
        .unwrap_or_default()
        .saturating_sub(16);
    if !(5..=max).contains(&size) {
        return Err(m.failure(Error(
            11603,
            "A message is larger than the simulator allows, or has no valid size.".into(),
        )));
    }
    m.size = size;
    Ok(m)
}

/// Reserve the body before the async reader allocates it.
pub fn packet_size(
    head: &[u8; 16],
    signed: bool,
    holds: impl FnOnce(usize) -> bool,
) -> io::Result<usize> {
    let m = header(head, signed)?;
    if !holds(m.size) {
        return Err(m.failure(Error(39,"The simulator keeps too much for its clients now. Send less at once, or read the replies first.".into())));
    }
    Ok(m.size)
}

/// Decode a complete frame without a second copy of the body.
pub fn packet_from(head: [u8; 16], mut bytes: Vec<u8>, signed: bool) -> io::Result<Packet> {
    let mut m = header(&head, signed)?;
    let size = m.size;
    if bytes.len() != size {
        return Err(m.failure(corrupt()));
    }
    let op = word(&head[12..]);
    let mut offset = 4;
    if m.old {
        let Some(end) = bytes[4..].iter().position(|&b| b == 0) else {
            return Err(m.failure(old_message()));
        };
        offset = 4 + end + 1 + 8;
        if !bytes[4..4 + end].ends_with(b".$cmd") || offset > bytes.len() {
            return Err(m.failure(old_message()));
        }
    } else if op == MSG {
        let flags = word(&bytes);
        if flags & 0xfffc != 0 {
            return Err(m.failure(Error(
                11603,
                "The message has flags that OP_MSG does not define.".into(),
            )));
        }
        if flags & 1 != 0 {
            let end = size - 4;
            if end < 4 {
                return Err(m.failure(corrupt()));
            }
            if checksum(&head, &bytes[..end]).to_le_bytes() != bytes[end..] {
                return Err(m.failure(Error(
                    11603,
                    "The checksum of the message does not match.".into(),
                )));
            }
            bytes.truncate(end);
        }
        // Only errors after successful framing honor moreToCome.
        m.silent = flags & 2 != 0;
    } else {
        return Err(m.failure(Error(
            11603,
            "The simulator reads OP_MSG only, without compression.".into(),
        )));
    }
    Ok(Packet {
        message: m,
        bytes,
        offset,
    })
}

impl Packet {
    pub fn decode(self) -> io::Result<Message> {
        let mut m = self.message;
        let bytes = &self.bytes[self.offset..];
        let body = if m.old {
            bson::document(bytes).and_then(|(doc, _)| {
                match doc.first().map(|(name, _)| name.as_str()) {
                    Some("hello" | "isMaster" | "ismaster") => Ok(doc),
                    _ => Err(old_message()),
                }
            })
        } else {
            sections(bytes)
        };
        match body {
            Ok(doc) => {
                m.body = doc;
                Ok(m)
            }
            Err(e) => {
                // The complete body was read. Depth errors are recoverable.
                // Malformed BSON and unsupported OP_QUERY commands end the session.
                let fatal = matches!(e.0, 11603 | 352);
                Err(m.failed(e, fatal))
            }
        }
    }
}

fn sections(mut bytes: &[u8]) -> Result<Doc> {
    let mut body = None;
    let mut sequences = Doc::new();
    while let Some((&kind, rest)) = bytes.split_first() {
        match kind {
            0 if body.is_none() => {
                let (doc, n) = bson::envelope(rest, 4)?;
                body = Some(doc);
                bytes = &rest[n..];
            }
            1 if rest.len() >= 5 && sequences.len() < 4 => {
                let size = usize::try_from(word(rest)).map_err(|_| corrupt())?;
                let sequence = rest.get(4..size).ok_or_else(corrupt)?;
                let end = sequence.iter().position(|&b| b == 0).ok_or_else(corrupt)?;
                let name = std::str::from_utf8(&sequence[..end]).map_err(|_| corrupt())?;
                if sequences.iter().any(|(key, _)| key == name) {
                    return Err(corrupt());
                }
                let mut docs = Vec::new();
                let mut data = &sequence[end + 1..];
                while !data.is_empty() {
                    let (doc, n) = bson::envelope(data, 2)?;
                    docs.push(B::Doc(doc));
                    data = &data[n..];
                }
                sequences.push((name.into(), B::Array(docs)));
                bytes = &rest[size..];
            }
            _ => return Err(corrupt()),
        }
    }
    let mut doc = body.filter(|d| !d.is_empty()).ok_or_else(corrupt)?;
    if sequences
        .iter()
        .any(|(key, _)| doc.iter().any(|(k, _)| key == k))
    {
        return Err(corrupt());
    }
    doc.extend(sequences);
    Ok(doc)
}

pub fn reply(output: &mut impl Write, message: &Message, answer: &[u8], id: i32) -> io::Result<()> {
    let (op, size) = if message.old { (1, 36) } else { (MSG, 21) };
    let length = i32::try_from(answer.len().saturating_add(size))
        .map_err(|_| io::ErrorKind::InvalidInput)?;
    let mut bytes = Vec::with_capacity(length as usize);
    for n in [length, id, message.id, op] {
        bytes.extend(n.to_le_bytes());
    }
    bytes.resize(size, 0);
    if message.old {
        bytes[32] = 1;
    }
    bytes.extend(answer);
    output.write_all(&bytes)
}

pub fn refusal(e: Error) -> Vec<u8> {
    bson::encode_limit(
        &vec![
            ("ok".into(), B::Double(0.)),
            ("errmsg".into(), B::String(e.1)),
            ("code".into(), B::Int(e.0)),
        ],
        MAX_MESSAGE,
    )
    .unwrap_or_default()
}

#[test]
fn split_frame_reuses_the_reserved_body_and_closes_on_unsupported_legacy_commands() {
    let mut header = [0; 16];
    header[4..8].copy_from_slice(&42i32.to_le_bytes());
    header[12..].copy_from_slice(&QUERY.to_le_bytes());
    let mut bytes = vec![0; 4];
    bytes.extend(b"admin.$cmd\0");
    bytes.extend([0; 8]);
    bytes.extend(bson::encode(&vec![("ping".into(), B::Int(1))]).unwrap());
    header[..4].copy_from_slice(&(16 + bytes.len() as i32).to_le_bytes());
    let size = packet_size(&header, false, |n| n == bytes.len()).unwrap();
    assert_eq!(size, bytes.len());
    let packet = packet_from(header, bytes, false).unwrap();
    let err = packet.decode().unwrap_err();
    let problem = err
        .get_ref()
        .unwrap()
        .downcast_ref::<ProtocolError>()
        .unwrap();
    assert_eq!(problem.error.0, 352);
    assert!(problem.fatal);
    let Err(err) = packet_from(header, vec![0; size], false) else {
        panic!("invalid namespace accepted");
    };
    let problem = err
        .get_ref()
        .unwrap()
        .downcast_ref::<ProtocolError>()
        .unwrap();
    assert_eq!(problem.error.0, 352);
    assert!(problem.fatal);
}
