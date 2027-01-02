// SPDX-License-Identifier: MIT
use super::*;
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, NO_PAD, URL_SAFE_NO_PAD as URL},
};
use hmac::{Hmac, KeyInit, Mac};
use serde::{Deserialize, Serialize};
use sha2::Sha256;

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Cursor {
    region: String,
    filter: String,
    limit: i64,
    revision: i64,
    after: String,
}

fn invalid() -> Error {
    Error(
        "InvalidMarkerException",
        "Invalid or stale local KMS alias marker.",
    )
}

fn mac(key: &[u8], data: &[u8]) -> Result<Hmac<Sha256>> {
    let mut h = Hmac::<Sha256>::new_from_slice(key).map_err(|_| Error::internal())?;
    h.update(data);
    Ok(h)
}

impl Cursor {
    fn marker(&self, key: &[u8]) -> Result<String> {
        // Every string is a validated ASCII region, UUID or alias name.
        // Declaration order is part of the Go marker format.
        let data = serde_json::to_vec(self).map_err(|_| Error::internal())?;
        let sig = mac(key, &data)?.finalize().into_bytes();
        Ok(format!("kmsa1.{}.{}", URL.encode(data), URL.encode(sig)))
    }
    fn resume(&mut self, key: &[u8], marker: &str) -> Result<()> {
        let mut parts = marker.split('.');
        let (Some("kmsa1"), Some(payload), Some(signature), None) =
            (parts.next(), parts.next(), parts.next(), parts.next())
        else {
            return Err(Error(
                "InvalidMarkerException",
                "Invalid local KMS alias marker.",
            ));
        };
        let codec = GeneralPurpose::new(
            &alphabet::URL_SAFE,
            NO_PAD.with_decode_allow_trailing_bits(true),
        );
        let decode = |part: &str| {
            codec
                .decode(part.replace(['\r', '\n'], ""))
                .map_err(|_| invalid())
        };
        let data = decode(payload)?;
        let signature = decode(signature)?;
        mac(key, &data)?
            .verify_slice(&signature)
            .map_err(|_| invalid())?;
        let saved: Self = serde_json::from_slice(&data).map_err(|_| invalid())?;
        if saved.region != self.region
            || saved.filter != self.filter
            || saved.limit != self.limit
            || saved.revision != self.revision
            || !customer(&saved.after)
        {
            return Err(invalid());
        }
        self.after = saved.after;
        Ok(())
    }
}

fn seconds(value: f64) -> Value {
    if value.fract() == 0.0 && value < i64::MAX as f64 {
        json!(value as i64)
    } else {
        json!(value)
    }
}

pub(super) fn list(
    tx: &Transaction<'_>,
    region: &str,
    input: &Input,
    allow: &mut Check<'_>,
) -> Result<Value> {
    let limit = input.limit;
    if !(1..=100).contains(&limit) || input.marker.len() > 1024 {
        return Err(Error::invalid());
    }
    authorize("kms:ListAliases", "*", allow)?;
    let mut filter = String::new();
    if !input.key_id.is_empty() {
        let id = store::id(region, &input.key_id)?;
        store::read(tx, region, id)?;
        filter = id.to_owned();
    }
    let (revision, secret) = state(tx, region)?;
    let mut cursor = Cursor {
        region: region.into(),
        filter,
        limit,
        revision,
        after: String::new(),
    };
    if !input.marker.is_empty() {
        cursor.resume(&secret, &input.marker)?;
    }
    let mut names = {
        let mut stmt=tx.prepare("SELECT name FROM aws_kms_aliases WHERE region=?1 AND name>?2 AND (?3='' OR key_id=?3) ORDER BY name LIMIT ?4")?;
        stmt.query_map(
            params![region, cursor.after, cursor.filter, limit + 1],
            |r| r.get::<_, String>(0),
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?
    };
    let truncated = names.len() > limit as usize;
    if truncated {
        names.pop();
    }
    let mut aliases = Vec::with_capacity(names.len());
    for name in &names {
        let row = read(tx, region, name)?;
        aliases.push(json!({"AliasArn":arn(region,name),"AliasName":name,"CreationDate":seconds(row.created),"LastUpdatedDate":seconds(row.updated),"TargetKeyId":row.target}));
    }
    let mut out = json!({"Aliases":aliases,"Truncated":truncated});
    if truncated {
        cursor.after = names.pop().ok_or_else(Error::internal)?;
        out["NextMarker"] = Value::String(cursor.marker(&secret)?);
    }
    Ok(out)
}
