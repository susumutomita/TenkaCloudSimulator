use super::*;
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, NO_PAD, URL_SAFE_NO_PAD},
};
use hmac::{Hmac, KeyInit, Mac};
use serde::{Deserialize, Serialize};
use sha2::Sha256;

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Cursor {
    region: String,
    name: String,
    prefix: String,
    state: String,
    last: String,
    limit: usize,
}
fn bad() -> Error {
    Error(
        "InvalidNextToken",
        "Invalid or differently scoped alarm continuation.".into(),
    )
}
fn mac(tx: &Transaction<'_>, data: &[u8]) -> Result<Hmac<Sha256>> {
    let key: String = tx.query_row(
        "SELECT secret FROM aws_cloudwatch_alarm_settings WHERE id=1",
        [],
        |r| r.get(0),
    )?;
    if key.len() != 64 || !key.is_ascii() {
        return Err(internal());
    }
    let mut bytes = [0u8; 32];
    for (i, b) in bytes.iter_mut().enumerate() {
        *b = u8::from_str_radix(&key[i * 2..i * 2 + 2], 16).map_err(|_| internal())?;
    }
    let mut mac = Hmac::<Sha256>::new_from_slice(&bytes).map_err(|_| internal())?;
    mac.update(data);
    Ok(mac)
}
fn marker(tx: &Transaction<'_>, region: &str, q: &AlarmDescribe) -> Result<String> {
    if q.token.is_empty() {
        return Ok(String::new());
    }
    let decoder = GeneralPurpose::new(
        &alphabet::URL_SAFE,
        NO_PAD.with_decode_allow_trailing_bits(true),
    );
    let bytes = decoder
        .decode(q.token.replace(['\r', '\n'], ""))
        .map_err(|_| bad())?;
    let (sig, data) = bytes.split_at_checked(32).ok_or_else(bad)?;
    mac(tx, data)?.verify_slice(sig).map_err(|_| bad())?;
    let c: Cursor = serde_json::from_slice(data).map_err(|_| bad())?;
    if c.region != region
        || c.name != q.name
        || c.prefix != q.prefix
        || c.state != q.state
        || c.limit != q.limit
        || !form::printable(&c.last, 255)
    {
        return Err(bad());
    }
    Ok(c.last)
}
fn cursor(tx: &Transaction<'_>, region: &str, q: &AlarmDescribe, last: String) -> Result<String> {
    let c = Cursor {
        region: region.into(),
        name: q.name.clone(),
        prefix: q.prefix.clone(),
        state: q.state.clone(),
        last,
        limit: q.limit,
    };
    let data = document::encode(&c)?;
    let mut bytes = mac(tx, data.as_bytes())?.finalize().into_bytes().to_vec();
    bytes.extend_from_slice(data.as_bytes());
    Ok(URL_SAFE_NO_PAD.encode(bytes))
}

pub(crate) fn describe_alarms(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    q: &AlarmDescribe,
    now: i64,
) -> Result<(Vec<MetricAlarm>, String)> {
    let after = marker(tx, region, q)?;
    let mut out = Vec::new();
    let mut performed = 0;
    for name in alarms::names(tx, region)? {
        if (!q.name.is_empty() && q.name != name) || !name.starts_with(&q.prefix) {
            continue;
        }
        let a = document::read(tx, region, &name)?.ok_or_else(internal)?;
        // Evaluation (including actions) precedes state and page filtering.
        let a = alarms::evaluate(tx, host, region, a, now, &mut performed)?;
        if name > after && (q.state.is_empty() || a.state_value == q.state) {
            out.push(a);
        }
    }
    let mut next = String::new();
    if out.len() > q.limit {
        out.truncate(q.limit);
        next = cursor(
            tx,
            region,
            q,
            out.last().ok_or_else(internal)?.alarm_name.clone(),
        )?;
    }
    Ok((out, next))
}
