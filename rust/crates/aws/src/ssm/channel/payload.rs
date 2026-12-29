// Decode in document order. Go validates each matching field, and null
// preserves the preceding value of a scalar.
use super::*;
use crate::parameters::wire::{Fields, normalize};
use serde_json::value::RawValue;
fn fields(raw: &[u8]) -> Result<Fields<'_>> {
    Ok(serde_json::from_slice::<Option<Fields>>(raw)?.unwrap_or_else(|| Fields(vec![])))
}
fn matches(k: &str, key: &str) -> bool {
    k.replace('ſ', "s")
        .replace('K', "k")
        .eq_ignore_ascii_case(key)
}
fn number(v: &Fields<'_>, key: &str, mut n: i64) -> Result<i64> {
    for (k, x) in &v.0 {
        if matches(k, key) && x.get() != "null" {
            n = x.get().parse()?;
        }
    }
    Ok(n)
}
pub(super) fn ack(data: &[u8]) -> Result<i64> {
    number(
        &fields(&normalize(data))?,
        "AcknowledgedMessageSequenceNumber",
        0,
    )
}
pub(super) fn handshake(data: &[u8]) -> Result<()> {
    let data = normalize(data);
    let mut statuses = Vec::new();
    for (k, x) in fields(&data)?.0 {
        if matches(&k, "ProcessedClientActions") {
            let entries =
                serde_json::from_str::<Option<Vec<&RawValue>>>(x.get())?.unwrap_or_default();
            // encoding/json reuses slice elements for repeated keys.
            // An empty or null slice drops the previously decoded fields.
            statuses.resize(entries.len(), 0);
            for (status, entry) in statuses.iter_mut().zip(entries) {
                *status = number(&fields(entry.get().as_bytes())?, "ActionStatus", *status)?;
            }
        }
    }
    ensure!(statuses == [1], INVALID);
    Ok(())
}
pub(super) fn size(data: &[u8]) -> Result<Input> {
    let mut rows = 0;
    let mut cols = 0;
    for (k, v) in fields(&normalize(data))?.0 {
        let field = if matches(&k, "Rows") {
            &mut rows
        } else if matches(&k, "Cols") {
            &mut cols
        } else {
            continue;
        };
        if let Some(n) = serde_json::from_str::<Option<u32>>(v.get())? {
            *field = n;
        }
    }
    Ok(Input::Size(
        rows.clamp(1, 300) as u16,
        cols.clamp(1, 500) as u16,
    ))
}
