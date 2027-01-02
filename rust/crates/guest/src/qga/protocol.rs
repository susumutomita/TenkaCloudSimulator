use super::{
    Command, Context, Error, MAX_FRAME_BYTES, MAX_OUTPUT_BYTES, MAX_REQUEST_BYTES, MAX_SYNC_BYTES,
    Reader, Result, Status,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde::{
    Serialize,
    de::{Deserializer, MapAccess, Visitor},
};
use serde_json::value::RawValue;
use std::{borrow::Cow, collections::BTreeMap, fmt, io};
use tokio::io::{AsyncBufReadExt, AsyncReadExt};

pub(super) enum Request<'a> {
    Sync(i64),
    Start(&'a Command),
    Poll(i64),
}

#[derive(Serialize)]
struct Message<'a, A> {
    execute: &'a str,
    arguments: A,
    id: i64,
}

#[derive(Serialize)]
#[serde(rename_all = "kebab-case")]
struct Arguments<'a> {
    path: &'a str,
    #[serde(skip_serializing_if = "<[String]>::is_empty")]
    arg: &'a [String],
    #[serde(skip_serializing_if = "String::is_empty")]
    input_data: String,
    capture_output: bool,
}

impl Request<'_> {
    pub(super) fn encode(&self, id: i64) -> Result<Vec<u8>> {
        let json = match self {
            Self::Sync(nonce) => serde_json::to_string(&Message {
                execute: "guest-sync-delimited",
                arguments: BTreeMap::from([("id", nonce)]),
                id,
            })?,
            Self::Poll(pid) => serde_json::to_string(&Message {
                execute: "guest-exec-status",
                arguments: BTreeMap::from([("pid", pid)]),
                id,
            })?,
            Self::Start(c) => serde_json::to_string(&Message {
                execute: "guest-exec",
                arguments: Arguments {
                    path: &c.path,
                    arg: &c.args,
                    input_data: STANDARD.encode(&c.stdin),
                    capture_output: true,
                },
                id,
            })?
            // Go's encoding/json escapes these characters before limiting bytes.
            .replace('&', r"\u0026")
            .replace('<', r"\u003c")
            .replace('>', r"\u003e")
            .replace('\u{2028}', r"\u2028")
            .replace('\u{2029}', r"\u2029"),
        };
        let mut wire = Vec::with_capacity(json.len() + 2);
        if matches!(self, Self::Sync(_)) {
            wire.push(0xff);
        }
        wire.extend_from_slice(json.as_bytes());
        wire.push(b'\n');
        if wire.len() > MAX_REQUEST_BYTES {
            return Err(Error::Limit("request"));
        }
        Ok(wire)
    }

    pub(super) async fn read(
        &self,
        reader: &mut Reader,
        id: i64,
        ctx: &Context,
    ) -> Result<Vec<u8>> {
        if let Self::Sync(nonce) = self {
            return sync(reader, id, *nonce, ctx).await;
        }
        let mut frame = Vec::new();
        reader
            .take((MAX_FRAME_BYTES + 1) as u64)
            .read_until(b'\n', &mut frame)
            .await?;
        if frame.last() != Some(&b'\n') {
            if frame.len() > MAX_FRAME_BYTES {
                return Err(Error::Limit("response frame"));
            }
            return Err(io::Error::from(io::ErrorKind::UnexpectedEof).into());
        }
        envelope(&frame, id)
    }
}

// Count every byte in the stale prefix, including all reset markers. A newline
// ends a candidate even when the ID or nonce is wrong. Preserve buffered data
// following the matching response for the next operation.
async fn sync(reader: &mut Reader, id: i64, nonce: i64, ctx: &Context) -> Result<Vec<u8>> {
    let mut active = false;
    let mut frame = Vec::new();
    let mut remaining = MAX_SYNC_BYTES;
    while remaining != 0 {
        ctx.check()?;
        let bytes = reader.fill_buf().await?;
        if bytes.is_empty() {
            return Err(io::Error::from(io::ErrorKind::UnexpectedEof).into());
        }
        let n = remaining.min(bytes.len());
        for (offset, byte) in bytes[..n].iter().copied().enumerate() {
            match byte {
                0xff => {
                    active = true;
                    frame.clear();
                }
                _ if !active => {}
                b'\n' => {
                    if let Ok(data) = envelope(&frame, id)
                        && std::str::from_utf8(&data)
                            .ok()
                            .and_then(|s| s.parse::<i64>().ok())
                            == Some(nonce)
                    {
                        reader.consume(offset + 1);
                        return Ok(data);
                    }
                    active = false;
                }
                _ if frame.len() == MAX_FRAME_BYTES => return Err(Error::Limit("sync frame")),
                _ => frame.push(byte),
            }
        }
        reader.consume(n);
        remaining -= n;
    }
    Err(Error::Limit("stale sync stream"))
}

type Fields<'a> = BTreeMap<String, &'a RawValue>;
struct Object<'a>(&'a [&'a str]);

impl<'de> Visitor<'de> for Object<'_> {
    type Value = Fields<'de>;

    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("QGA object")
    }

    fn visit_map<A: MapAccess<'de>>(
        self,
        mut map: A,
    ) -> std::result::Result<Self::Value, A::Error> {
        let mut fields = Fields::new();
        while let Some(key) = map.next_key::<String>()? {
            if !self.0.contains(&key.as_str()) || fields.contains_key(&key) {
                return Err(serde::de::Error::custom("unknown or duplicate QGA field"));
            }
            let value: &RawValue = map.next_value()?;
            if value.get() == "null" {
                return Err(serde::de::Error::custom("null QGA field"));
            }
            fields.insert(key, value);
        }
        Ok(fields)
    }
}

fn object<'a>(data: &'a [u8], allowed: &[&str]) -> Result<Fields<'a>> {
    let mut parser = serde_json::Deserializer::from_slice(data);
    let fields = parser.deserialize_map(Object(allowed))?;
    parser.end()?;
    Ok(fields)
}

fn field<'a>(fields: &Fields<'a>, name: &str) -> Result<&'a str> {
    fields.get(name).map(|v| v.get()).ok_or(Error::Protocol)
}

// Unlike QMP, Go's QGA decoder replaces each invalid UTF-8 byte within a
// string, in addition to replacing unpaired UTF-16 escape sequences.
fn envelope(data: &[u8], id: i64) -> Result<Vec<u8>> {
    let input = if std::str::from_utf8(data).is_ok() {
        Cow::Borrowed(data)
    } else {
        let mut bytes = Vec::new();
        for part in data.utf8_chunks() {
            bytes.extend_from_slice(part.valid().as_bytes());
            for _ in part.invalid() {
                bytes.extend_from_slice("\u{fffd}".as_bytes());
            }
        }
        Cow::Owned(bytes)
    };
    let input = tenka_sim_wire::local::local_unicode(&input).ok_or(Error::Protocol)?;
    let fields = object(&input, &["return", "error", "id"])?;
    if fields.len() != 2 || field(&fields, "id")?.parse::<i64>() != Ok(id) {
        return Err(Error::Protocol);
    }
    if let Some(result) = fields.get("return") {
        return Ok(result.get().as_bytes().to_vec());
    }
    let remote = object(field(&fields, "error")?.as_bytes(), &["class", "desc"])?;
    let class: String = serde_json::from_str(field(&remote, "class")?)?;
    if class.is_empty() {
        return Err(Error::Protocol);
    }
    Err(Error::Remote {
        class,
        description: serde_json::from_str(field(&remote, "desc")?)?,
    })
}

pub(super) fn pid(data: &[u8]) -> Result<i64> {
    let fields = object(data, &["pid"])?;
    field(&fields, "pid")?
        .parse()
        .ok()
        .filter(|pid| *pid > 0)
        .ok_or(Error::Protocol)
}

pub(super) fn status(data: &[u8]) -> Result<Status> {
    let fields = object(
        data,
        &[
            "exited",
            "exitcode",
            "signal",
            "out-data",
            "err-data",
            "out-truncated",
            "err-truncated",
        ],
    )?;
    let exited: bool = serde_json::from_str(field(&fields, "exited")?)?;
    if !exited {
        return if fields.len() == 1 {
            Ok(Status::default())
        } else {
            Err(Error::Protocol)
        };
    }
    let signed = |key| {
        fields
            .get(key)
            .map(|v| v.get().parse::<i64>().map_err(|_| Error::Protocol))
            .transpose()
    };
    let (exit_code, signal) = (signed("exitcode")?, signed("signal")?);
    if exit_code.is_some() == signal.is_some() {
        return Err(Error::Protocol);
    }
    let truncated = |key| {
        fields
            .get(key)
            .map(|v| serde_json::from_str::<bool>(v.get()))
            .transpose()
            .map(Option::unwrap_or_default)
    };
    let out = truncated("out-truncated")?;
    let err = truncated("err-truncated")?;
    let encoded = |key| {
        fields
            .get(key)
            .map(|v| serde_json::from_str::<String>(v.get()))
            .transpose()
            .map(Option::unwrap_or_default)
    };
    let stdout = encoded("out-data")?;
    let stderr = encoded("err-data")?;
    if out || err {
        return Err(Error::OutputTruncated);
    }
    let stdout = decode(&stdout, MAX_OUTPUT_BYTES)?;
    let stderr = decode(&stderr, MAX_OUTPUT_BYTES - stdout.len())?;
    Ok(Status {
        exited,
        exit_code,
        signal,
        stdout,
        stderr,
    })
}

fn decode(encoded: &str, remaining: usize) -> Result<Vec<u8>> {
    let padding = usize::from(encoded.ends_with("==")) + usize::from(encoded.ends_with('='));
    if (encoded.len() / 4 * 3).saturating_sub(padding) > remaining {
        return Err(Error::Limit("decoded output"));
    }
    // STANDARD requires canonical padding and zero trailing bits.
    STANDARD.decode(encoded).map_err(|_| Error::Protocol)
}
