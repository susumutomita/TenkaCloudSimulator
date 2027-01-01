//! Messages with their headers, as they are on the connection.
use super::{
    MAX_MESSAGE, MAX_SKIPPED, MAX_UNSIGNED,
    session::{Message, Reply},
    wire::{Reader, Refusal},
};
use std::borrow::Cow;

/// The versions of the protocol that the simulator has.
const NEWEST: u8 = 4;
/// Older versions have another header, so nothing of it is known.
const OLDEST: u8 = 3;
const PAYLOAD: u8 = 0x04;
const TRACING: u8 = 0x02;
const ERROR: u8 = 0x00;
pub const HEADER: usize = 9;

fn unsupported(version: u8) -> Refusal {
    Refusal::protocol(format!(
        "Invalid or unsupported protocol version ({version}); supported versions are (3/v3, 4/v4)"
    ))
}
pub fn first(version: u8) -> Result<(), Refusal> {
    if version < OLDEST {
        return Err(unsupported(version));
    }
    Ok(())
}

#[derive(Clone, Copy)]
pub struct Header {
    version: u8,
    flags: u8,
    pub stream: [u8; 2],
    opcode: u8,
    pub size: usize,
}
impl Header {
    pub fn read([version, flags, a, b, opcode, size @ ..]: [u8; HEADER]) -> Self {
        Self {
            version,
            flags,
            stream: [a, b],
            opcode,
            size: u32::from_be_bytes(size) as usize,
        }
    }
    /// A longer message ends the connection.
    pub fn fits(&self, signed: bool) -> Result<(), Refusal> {
        if self.size > MAX_SKIPPED || !signed && self.size > MAX_UNSIGNED {
            return Err(Refusal::protocol(format!(
                "The simulator reads messages of at most {MAX_MESSAGE} bytes, and of {MAX_UNSIGNED} bytes before the client signed in."
            )));
        }
        Ok(())
    }
    /// A message that is not read is skipped to its end, which keeps the
    /// connection, as Cassandra does.
    pub fn readable(&self) -> Result<(), Refusal> {
        if self.size > MAX_MESSAGE {
            return Err(Refusal::invalid(format!(
                "The simulator reads messages of at most {MAX_MESSAGE} bytes."
            )));
        }
        Ok(())
    }

    /// Open a message whose body was read. `kept` is what was counted for it.
    pub fn open(&self, mut body: Vec<u8>, kept: usize) -> Result<Message, Refusal> {
        let mut flags = self.flags;
        if flags & PAYLOAD != 0 && self.version == NEWEST {
            // This is for custom query handlers, of which there are none.
            let mut reader = Reader::new(&body);
            for _ in 0..reader.short() {
                if reader.failed() {
                    break;
                }
                reader.short_bytes();
                reader.value();
            }
            reader.check()?;
            let payload = body.len() - reader.data.len();
            body.drain(..payload);
            flags &= !PAYLOAD;
        }
        if flags & TRACING != 0 {
            return Err(Refusal::invalid("The simulator does not trace requests."));
        }
        if flags != 0 {
            return Err(Refusal::protocol(format!(
                "The simulator does not support the flags 0x{flags:02x}: it offers no compression."
            )));
        }
        Ok(Message {
            version: self.version,
            opcode: self.opcode,
            body,
            kept,
        })
    }
    /// The version of the answer, once the message was read.
    pub fn version(&self) -> Result<u8, Refusal> {
        if self.version > NEWEST {
            return Err(unsupported(self.version & 0x7f));
        }
        Ok(self.version)
    }
}

/// An answer in the version of its request. One without a known version has the
/// newest.
pub fn write(version: Option<u8>, stream: [u8; 2], answer: Result<&Reply, &Refusal>) -> Vec<u8> {
    let (opcode, body) = match answer {
        Ok(reply) => (reply.opcode, Cow::Borrowed(reply.body.as_slice())),
        Err(refusal) => (ERROR, Cow::Owned(refusal.body())),
    };
    let mut out = Vec::with_capacity(HEADER + body.len());
    out.extend([0x80 | version.unwrap_or(NEWEST), 0]);
    out.extend(stream);
    out.push(opcode);
    out.extend((body.len() as u32).to_be_bytes());
    out.extend_from_slice(&body);
    out
}
