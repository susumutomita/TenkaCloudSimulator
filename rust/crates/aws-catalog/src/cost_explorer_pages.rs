//! Stateless cursors belong to one simulator process and authenticated principal.
//! The host supplies its random per-engine key, never an SDK request field.
use super::{Fault, ReportError, Sample};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use hmac::{Hmac, KeyInit, Mac};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;

pub struct Session<'a> {
    pub principal: &'a str,
    pub page_key: &'a [u8; 32],
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Cursor {
    op: String,
    principal: String,
    scope: String,
    observed: String,
    offset: usize,
}
fn encode(v: &impl Serialize) -> Result<Vec<u8>, Fault> {
    Ok(serde_json::to_string(v)?
        .replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029")
        .into_bytes())
}
fn hash(v: &impl Serialize) -> Result<String, Fault> {
    use std::fmt::Write;
    let mut out = String::with_capacity(64);
    for byte in Sha256::digest(encode(v)?) {
        write!(&mut out, "{byte:02x}").expect("writing to string")
    }
    Ok(out)
}
impl Session<'_> {
    fn mac(&self, body: &[u8]) -> Hmac<Sha256> {
        let mut mac = Hmac::<Sha256>::new_from_slice(self.page_key).expect("32-byte key");
        mac.update(body);
        mac
    }
    fn read(&self, raw: &Value) -> Result<Cursor, Fault> {
        let raw = raw
            .as_str()
            .filter(|s| s.len() <= 1366)
            .ok_or(Fault::InvalidToken)?;
        let wire = URL_SAFE_NO_PAD
            .decode(raw)
            .map_err(|_| Fault::InvalidToken)?;
        if !(33..=1024).contains(&wire.len()) {
            return Err(Fault::InvalidToken);
        }
        let (body, sig) = wire.split_at(wire.len() - 32);
        self.mac(body)
            .verify_slice(sig)
            .map_err(|_| Fault::InvalidToken)?;
        serde_json::from_slice(body).map_err(|_| Fault::InvalidToken)
    }
    fn issue(&self, cursor: &Cursor) -> Result<String, Fault> {
        let mut wire = encode(cursor)?;
        let sig = self.mac(&wire).finalize().into_bytes();
        wire.extend_from_slice(&sig);
        if wire.len() > 1024 {
            return Err(Fault::Limit);
        }
        Ok(URL_SAFE_NO_PAD.encode(wire))
    }
}
pub(super) struct Page {
    pub range: std::ops::Range<usize>,
    pub next: Option<String>,
}
pub(super) fn select(
    session: Option<&Session<'_>>,
    op: &str,
    input: &Value,
    samples: &BTreeMap<i64, Sample>,
    count: usize,
) -> Result<Page, ReportError> {
    let limit = if op == "GetCostAndUsage" { 4 } else { 16 };
    let token = input.get("NextPageToken");
    if count <= limit && token.is_none() {
        return Ok(Page {
            range: 0..count,
            next: None,
        });
    }
    let session = session
        .filter(|s| !s.principal.is_empty())
        .ok_or(Fault::Unsupported)?;
    let mut args = input.clone();
    args.as_object_mut()
        .ok_or(Fault::Invalid)?
        .remove("NextPageToken");
    let mut cursor = Cursor {
        op: op.into(),
        principal: session.principal.into(),
        scope: hash(&args)?,
        observed: hash(&samples.values().collect::<Vec<_>>())?,
        offset: 0,
    };
    if let Some(token) = token {
        let old = session.read(token)?;
        if old.op != op || old.principal != session.principal {
            return Err(Fault::InvalidToken.into());
        }
        if old.scope != cursor.scope || old.observed != cursor.observed {
            return Err(ReportError::RequestChanged);
        }
        if old.offset == 0 || old.offset >= count {
            return Err(Fault::InvalidToken.into());
        }
        cursor.offset = old.offset;
    }
    let range = cursor.offset..count.min(cursor.offset + limit);
    cursor.offset = range.end;
    let next = (range.end < count)
        .then(|| session.issue(&cursor))
        .transpose()?;
    Ok(Page { range, next })
}
