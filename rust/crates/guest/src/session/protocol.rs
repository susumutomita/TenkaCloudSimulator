//! TCS1 frames for one private duplex stream. The two sequence counters are
//! independent. A failed write or interrupted read requires closing the stream.
use super::{Error, Result};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};

pub type Id = [u8; 16];
pub const MAX_PAYLOAD: usize = 8192;
const HEADER: usize = 36;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(u8)]
pub enum Kind {
    Hello = 1,
    Start,
    Ready,
    Input,
    Output,
    Resize,
    Close,
    Exit,
    Failure,
}

impl TryFrom<u8> for Kind {
    type Error = Error;
    fn try_from(value: u8) -> Result<Self> {
        use Kind::*;
        [
            Hello, Start, Ready, Input, Output, Resize, Close, Exit, Failure,
        ]
        .into_iter()
        .find(|kind| *kind as u8 == value)
        .ok_or(Error::Protocol)
    }
}

pub fn valid_uuid(value: &str) -> bool {
    value.len() == 36
        && value.bytes().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => b == b'-',
            _ => matches!(b,b'0'..=b'9'|b'a'..=b'f'),
        })
}

fn valid_size(rows: u16, cols: u16) -> bool {
    (1..=300).contains(&rows) && (1..=500).contains(&cols)
}

pub fn size(rows: u16, cols: u16) -> Result<Vec<u8>> {
    if !valid_size(rows, cols) {
        return Err(Error::Protocol);
    }
    Ok([rows.to_be_bytes(), cols.to_be_bytes()].concat())
}

#[derive(PartialEq, Eq)]
pub struct Frame {
    pub kind: Kind,
    pub session: Id,
    pub payload: Vec<u8>,
}

impl Frame {
    pub fn valid(&self) -> bool {
        use Kind::*;
        if self.payload.len() > MAX_PAYLOAD || (self.kind == Hello) != (self.session == [0; 16]) {
            return false;
        }
        match (self.kind, self.payload.as_slice()) {
            (Hello, data) => std::str::from_utf8(data).is_ok_and(valid_uuid),
            (Start | Resize, &[a, b, c, d]) => {
                valid_size(u16::from_be_bytes([a, b]), u16::from_be_bytes([c, d]))
            }
            (Ready | Close, []) | (Exit, [_, _, _, _]) => true,
            (Input | Output, data) => !data.is_empty(),
            (Failure, b"unavailable" | b"overflow" | b"protocol") => true,
            _ => false,
        }
    }

    fn encoded(&self, sequence: u64) -> Result<Vec<u8>> {
        if !self.valid() {
            return Err(Error::Protocol);
        }
        let mut wire = Vec::with_capacity(HEADER + self.payload.len());
        wire.extend_from_slice(b"TCS1");
        wire.extend_from_slice(&[self.kind as u8, 0, 0, 0]);
        wire.extend_from_slice(&sequence.to_be_bytes());
        wire.extend_from_slice(&self.session);
        wire.extend_from_slice(&(self.payload.len() as u32).to_be_bytes());
        wire.extend_from_slice(&self.payload);
        Ok(wire)
    }
}

pub struct Codec<S> {
    pub(super) stream: S,
    pub(super) received: u64,
    pub(super) sent: u64,
}

impl<S> Codec<S> {
    pub fn new(stream: S) -> Self {
        Self {
            stream,
            received: 0,
            sent: 0,
        }
    }
}

impl<S: AsyncRead + Unpin> Codec<S> {
    pub async fn read(&mut self) -> Result<Frame> {
        let mut header = [0; HEADER];
        self.stream.read_exact(&mut header).await?;
        let expected = self.received.checked_add(1).ok_or(Error::Protocol)?;
        if &header[..4] != b"TCS1"
            || header[5..8] != [0; 3]
            || header[8..16] != expected.to_be_bytes()
        {
            return Err(Error::Protocol);
        }
        let n = u32::from_be_bytes(header[32..].try_into().unwrap()) as usize;
        if n > MAX_PAYLOAD {
            return Err(Error::Protocol);
        }
        let mut payload = vec![0; n];
        self.stream.read_exact(&mut payload).await?;
        let frame = Frame {
            kind: header[4].try_into()?,
            session: header[16..32].try_into().unwrap(),
            payload,
        };
        if !frame.valid() {
            return Err(Error::Protocol);
        }
        self.received = expected;
        Ok(frame)
    }
}

impl<S: AsyncWrite + Unpin> Codec<S> {
    pub async fn write(&mut self, frame: &Frame) -> Result<()> {
        let next = self.sent.checked_add(1).ok_or(Error::Protocol)?;
        let wire = frame.encoded(next)?;
        let mut remaining = wire.as_slice();
        while !remaining.is_empty() {
            let n = self.stream.write(remaining).await?;
            if n == 0 || n > remaining.len() {
                return Err(std::io::ErrorKind::WriteZero.into());
            }
            remaining = &remaining[n..];
        }
        self.stream.flush().await?;
        self.sent = next;
        Ok(())
    }
}
