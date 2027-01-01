use super::*;
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, NO_PAD},
};

// Go's RawURLEncoding ignores CR/LF and does not require zero trailing bits.
const CODEC: GeneralPurpose = GeneralPurpose::new(
    &alphabet::URL_SAFE,
    NO_PAD.with_decode_allow_trailing_bits(true),
);

fn after(region: &str, marker: &str) -> Result<String> {
    if marker.is_empty() {
        return Ok(String::new());
    }
    let encoded = marker.strip_prefix("kms1.").ok_or_else(Error::invalid)?;
    let raw = CODEC
        .decode(encoded.replace(['\r', '\n'], ""))
        .map_err(|_| Error::invalid())?;
    let token = std::str::from_utf8(&raw).map_err(|_| Error::invalid())?;
    let (scope, key) = token.split_once('\0').ok_or_else(Error::invalid)?;
    if scope != region || !uuid(key) {
        return Err(Error::invalid());
    }
    Ok(key.into())
}

pub(super) fn keys(
    db: &mut Connection,
    host: &dyn Host,
    region: &str,
    limit: i64,
    marker: &str,
) -> Result<Value> {
    if !REGIONS.contains(&region) || !(1..=1000).contains(&limit) {
        return Err(Error::invalid());
    }
    let cursor = after(region, marker)?;
    let tx = begin(db, host)?;
    let mut keys = Vec::new();
    let mut next = None;
    {
        let mut stmt = tx.prepare(
            "SELECT key_id FROM aws_kms_keys WHERE region=? AND key_id>? ORDER BY key_id LIMIT ?",
        )?;
        let ids = stmt.query_map(params![region, cursor, limit + 1], |r| {
            r.get::<_, String>(0)
        })?;
        let mut last = String::new();
        for id in ids {
            let id = id?;
            if !uuid(&id) {
                return Err(Error::internal());
            }
            if keys.len() == limit as usize {
                next = Some(format!(
                    "kms1.{}",
                    CODEC.encode(format!("{region}\0{last}"))
                ));
                break;
            }
            keys.push(json!({"KeyId":id,"KeyArn":arn(region,&id)}));
            last = id;
        }
    }
    tx.commit()?;
    let mut out = json!({"Keys":keys,"Truncated":next.is_some()});
    if let Some(marker) = next {
        out["NextMarker"] = Value::String(marker)
    }
    Ok(out)
}
