//! RESP arrays of binary arguments and bounded RESP2/RESP3 replies.
use std::{
    fmt,
    io::{self, BufWriter, Write},
};

#[cfg(test)]
mod tests;

pub const MAX_ARGS: usize = 10_000;
pub const MAX_COMMAND: usize = 1 << 20;
pub const MAX_REPLY: usize = 64 << 20;
pub const MAX_LINE: usize = 16 << 10;
/// An array length, a length and terminator per argument, and its data.
/// Do not reserve this theoretical maximum up front.
pub const MAX_FRAME: usize = MAX_LINE + MAX_ARGS * (MAX_LINE + 2) + MAX_COMMAND;

#[derive(Clone, Debug, PartialEq)]
pub enum Reply {
    Null,
    NoneArray,
    Status(String),
    Error(String),
    BinaryError(Vec<u8>),
    Bulk(Vec<u8>),
    Integer(i64),
    Float(f64),
    Array(Vec<Reply>),
    Map(Vec<Reply>),
    Set(Vec<Reply>),
    Raw(Vec<Vec<u8>>),
    Scores(Vec<(Vec<u8>, f64)>),
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Error {
    Protocol,
    ReplyLimit,
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::Protocol => "the client broke the protocol",
            Self::ReplyLimit => "nothing was changed: in the simulator, a command or EXEC replies with at most 64 MB, and the replies that clients have not read with at most 128 MB",
        })
    }
}
impl std::error::Error for Error {}
impl Error {
    pub fn reply(self) -> Reply {
        Reply::Error(match self {
            Self::Protocol => "ERR Protocol error: send at most 10000 arguments and 1 MB per command, as RESP arrays of bulk strings.".into(),
            Self::ReplyLimit => format!("ERR {self}"),
        })
    }
}

pub fn length(input: &mut &[u8], kind: u8, most: usize) -> Result<Option<usize>, Error> {
    let prefix = &input[..input.len().min(MAX_LINE)];
    let Some(end) = prefix.iter().position(|&b| b == b'\n') else {
        return if prefix.len() == MAX_LINE {
            Err(Error::Protocol)
        } else {
            Ok(None)
        };
    };
    if end < 3 || prefix[0] != kind || prefix[end - 1] != b'\r' {
        return Err(Error::Protocol);
    }
    // Go's Atoi accepts leading zeroes, an explicit plus, and negative zero.
    let size = std::str::from_utf8(&prefix[1..end - 1])
        .ok()
        .and_then(|v| v.parse::<i64>().ok())
        .and_then(|v| usize::try_from(v).ok())
        .filter(|&v| v <= most)
        .ok_or(Error::Protocol)?;
    *input = &input[end + 1..];
    Ok(Some(size))
}

pub type Command = Vec<Vec<u8>>;
/// Consume exactly one frame. An empty array is valid and the caller skips
/// it. A partial frame requests more data; EOF then ends the session quietly.
pub fn parse(input: &[u8]) -> Result<Option<(Command, usize)>, Error> {
    let mut rest = input;
    let Some(count) = length(&mut rest, b'*', MAX_ARGS)? else {
        return Ok(None);
    };
    let mut left = MAX_COMMAND;
    let mut parts = Vec::new();
    for _ in 0..count {
        let Some(size) = length(&mut rest, b'$', left)? else {
            return Ok(None);
        };
        let Some((value, tail)) = rest.split_at_checked(size + 2) else {
            return Ok(None);
        };
        if !value.ends_with(b"\r\n") {
            return Err(Error::Protocol);
        }
        parts.push(&value[..size]);
        left -= size;
        rest = tail;
    }
    // Only copy completed frames, never the following pipelined bytes.
    Ok(Some((
        parts.into_iter().map(<[u8]>::to_vec).collect(),
        input.len() - rest.len(),
    )))
}

pub fn number(value: f64) -> String {
    if value != 0.0 && !(1e-5..1e21).contains(&value.abs()) {
        return crate::xml::float(value);
    }
    let shortest = value.to_string();
    // At the shortest fixed precision Go rounds ties to even.
    if let Some((_, fraction)) = shortest.split_once('.') {
        let places = fraction.len();
        return format!("{value:.places$}");
    }
    shortest
}

fn bounded(written: usize, additional: usize) -> Result<usize, Error> {
    written
        .checked_add(additional)
        .filter(|&size| size <= MAX_REPLY)
        .ok_or(Error::ReplyLimit)
}
struct Sink<F> {
    bytes: Vec<u8>,
    holds: F,
}
impl<F: FnMut(usize) -> bool> Write for Sink<F> {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        let size = bounded(self.bytes.len(), buf.len()).map_err(io::Error::other)?;
        if !(self.holds)(size) {
            return Err(io::Error::other(Error::ReplyLimit));
        }
        self.bytes.extend_from_slice(buf);
        Ok(buf.len())
    }
    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

/// Account cumulative reply bytes before retaining them. The caller includes
/// queued commands and watched keys in each reservation, then restores that
/// charge alone once the transaction's reply is sent or discarded.
pub fn encode_checked(
    reply: &Reply,
    resp3: bool,
    holds: impl FnMut(usize) -> bool,
) -> Result<Vec<u8>, Error> {
    let mut writer = BufWriter::with_capacity(
        4096,
        Sink {
            bytes: Vec::new(),
            holds,
        },
    );
    let result = write_reply(&mut writer, reply, resp3).and_then(|()| writer.flush());
    // Never retry the rejected buffer in Drop.
    let (sink, _) = writer.into_parts();
    result.map_err(|_| Error::ReplyLimit)?;
    Ok(sink.bytes)
}
pub fn encode(reply: &Reply, resp3: bool) -> Result<Vec<u8>, Error> {
    encode_checked(reply, resp3, |_| true)
}

fn bulk(out: &mut impl Write, bytes: &[u8]) -> io::Result<()> {
    write!(out, "${}\r\n", bytes.len())?;
    out.write_all(bytes)?;
    out.write_all(b"\r\n")
}
fn float(out: &mut impl Write, value: f64, resp3: bool) -> io::Result<()> {
    let text = number(value);
    if resp3 {
        write!(out, ",{text}\r\n")
    } else {
        bulk(out, text.as_bytes())
    }
}
fn write_reply(out: &mut impl Write, reply: &Reply, resp3: bool) -> io::Result<()> {
    use Reply::*;
    match reply {
        Null | NoneArray if resp3 => out.write_all(b"_\r\n"),
        Null => out.write_all(b"$-1\r\n"),
        NoneArray => out.write_all(b"*-1\r\n"),
        Status(s) => write!(out, "+{s}\r\n"),
        BinaryError(s) => {
            out.write_all(b"-")?;
            out.write_all(s)?;
            out.write_all(b"\r\n")
        }
        Error(s) => write!(out, "-{}\r\n", s.replace(['\r', '\n'], " ")),
        Bulk(bytes) => bulk(out, bytes),
        Integer(n) => write!(out, ":{n}\r\n"),
        Float(v) => float(out, *v, resp3),
        Raw(parts) => parts.iter().try_for_each(|part| out.write_all(part)),
        Array(items) | Map(items) | Set(items) => {
            let (kind, count) = match reply {
                Map(_) if resp3 => ('%', items.len() / 2),
                Set(_) if resp3 => ('~', items.len()),
                _ => ('*', items.len()),
            };
            write!(out, "{kind}{count}\r\n")?;
            items
                .iter()
                .try_for_each(|item| write_reply(out, item, resp3))
        }
        Scores(pairs) => {
            let count = if resp3 { pairs.len() } else { 2 * pairs.len() };
            write!(out, "*{count}\r\n")?;
            for (member, score) in pairs {
                if resp3 {
                    out.write_all(b"*2\r\n")?
                }
                bulk(out, member)?;
                float(out, *score, resp3)?;
            }
            Ok(())
        }
    }
}

// Go preserves invalid bytes in Redis error messages, sanitizing only CR/LF.
pub(super) fn argument_error(prefix: &str, value: &[u8], suffix: &str) -> Reply {
    let mut message = [prefix.as_bytes(), value, suffix.as_bytes()].concat();
    for byte in &mut message {
        if matches!(*byte, b'\r' | b'\n') {
            *byte = b' ';
        }
    }
    match String::from_utf8(message) {
        Ok(s) => Reply::Error(s),
        Err(e) => Reply::BinaryError(e.into_bytes()),
    }
}
