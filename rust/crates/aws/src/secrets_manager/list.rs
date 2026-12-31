//! The continuation format is shared with the Go simulator. Signed field
//! order and expiry are part of the persisted pagination contract.
use super::{Error, Metadata, ResultOf, resolve, versions};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD as URL};
use hmac::{Hmac, KeyInit, Mac};
use rusqlite::{Connection, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::Sha256;
use std::collections::BTreeSet;
use tenka_sim_core::Host;

#[derive(Serialize, Deserialize)]
struct Cursor {
    r: String,
    b: String,
    o: String,
    n: String,
    c: i64,
    a: String,
    e: i64,
}
#[derive(Serialize, Deserialize)]
struct VersionCursor {
    d: String,
    r: String,
    a: String,
    i: bool,
    c: i64,
    v: String,
    e: i64,
}
const DAY: i64 = 86_400_000;
pub fn initialize(db: &Connection, host: &dyn Host) -> ResultOf<()> {
    let mut key = [0; 32];
    host.random(&mut key).map_err(|_| Error::Internal)?;
    db.execute(
        "INSERT OR IGNORE INTO aws_secret_settings VALUES(1,?)",
        [&key],
    )?;
    mac(db).map(|_| ())
}
fn mac(db: &Connection) -> ResultOf<Hmac<Sha256>> {
    let key: [u8; 32] = db.query_row(
        "SELECT cursor_key FROM aws_secret_settings WHERE id=1",
        [],
        |r| r.get(0),
    )?;
    Hmac::<Sha256>::new_from_slice(&key).map_err(|_| Error::Internal)
}
fn encode(db: &Connection, c: &impl Serialize) -> ResultOf<String> {
    let text = serde_json::to_string(c)
        .map_err(|_| Error::Internal)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029");
    let mut auth = mac(db)?;
    auth.update(text.as_bytes());
    Ok(format!(
        "{}.{}",
        URL.encode(text),
        URL.encode(auth.finalize().into_bytes())
    ))
}
fn decode<T: serde::de::DeserializeOwned>(db: &Connection, raw: &str) -> ResultOf<T> {
    if raw.len() > 4096 {
        return Err(Error::InvalidNextToken);
    }
    let (payload, signature) = raw.split_once('.').ok_or(Error::InvalidNextToken)?;
    let bytes = URL.decode(payload).map_err(|_| Error::InvalidNextToken)?;
    let signed = URL.decode(signature).map_err(|_| Error::InvalidNextToken)?;
    let mut auth = mac(db)?;
    auth.update(&bytes);
    auth.verify_slice(&signed)
        .map_err(|_| Error::InvalidNextToken)?;
    serde_json::from_slice(&bytes).map_err(|_| Error::InvalidNextToken)
}
pub(super) struct Page<'a> {
    pub limit: usize,
    pub next: Option<&'a str>,
    pub now: i64,
}
impl Page<'_> {
    pub fn secrets(&self, db: &Connection, region: &str, by: &str, order: &str) -> ResultOf<Value> {
        let cursor: Option<Cursor> =
            self.next
                .map(|s| decode(db, s))
                .transpose()
                .map_err(|e| match e {
                    Error::InvalidNextToken => Error::InvalidParameter,
                    _ => e,
                })?;
        if cursor
            .as_ref()
            .is_some_and(|c| c.r != region || c.b != by || c.o != order || c.e <= self.now)
        {
            return Err(Error::InvalidParameter);
        }
        let column = if by == "name" { "name" } else { "created" };
        let (op, dir) = if order == "asc" {
            (">", "ASC")
        } else {
            ("<", "DESC")
        };
        let query = format!(
            "SELECT arn FROM aws_secrets WHERE region=?1 AND (?2 IS NULL OR ({column},arn) {op} (?2,?3)) ORDER BY {column} {dir},arn {dir} LIMIT ?4"
        );
        let position = cursor.as_ref().map(|c| {
            if by == "name" {
                rusqlite::types::Value::Text(c.n.clone())
            } else {
                rusqlite::types::Value::Integer(c.c)
            }
        });
        let after = cursor.as_ref().map(|c| c.a.as_str());
        let mut stmt = db.prepare(&query)?;
        let mut rows = stmt.query(params![region, position, after, self.limit as i64 + 1])?;
        let mut entries = Vec::new();
        while let Some(row) = rows.next()? {
            let arn: String = row.get(0)?;
            let meta = resolve(db, region, &arn).map_err(|_| Error::Internal)?;
            if meta.identity.arn != arn {
                return Err(Error::Internal);
            }
            entries.push(meta)
        }
        let mut out = json!({});
        if entries.len() > self.limit {
            entries.pop();
            let last = entries.last().ok_or(Error::Internal)?;
            out["NextToken"] = json!(encode(
                db,
                &Cursor {
                    r: region.into(),
                    b: by.into(),
                    o: order.into(),
                    n: last.identity.name.clone(),
                    c: last.created,
                    a: last.identity.arn.clone(),
                    e: self.now.checked_add(DAY).ok_or(Error::Internal)?
                }
            )?);
        }
        let items = entries
            .iter()
            .map(|m| versions::metadata(db, region, m, "SecretVersionsToStages"))
            .collect::<ResultOf<Vec<_>>>()?;
        out["SecretList"] = Value::Array(items);
        Ok(out)
    }
    pub fn versions(
        &self,
        db: &Connection,
        region: &str,
        m: &Metadata,
        include: bool,
    ) -> ResultOf<Value> {
        let arn = m.identity.arn.as_str();
        let cursor: Option<VersionCursor> = self.next.map(|s| decode(db, s)).transpose()?;
        if cursor.as_ref().is_some_and(|c| {
            c.d != "secret-versions-v1"
                || c.r != region
                || c.a != arn
                || c.i != include
                || c.c < 0
                || !versions::token(&c.v)
                || c.e <= self.now
        }) {
            return Err(Error::InvalidNextToken);
        }
        let mut stmt=db.prepare("SELECT version_id,created FROM aws_secret_versions WHERE region=? AND arn=? ORDER BY created,version_id LIMIT 101")?;
        let mut rows = stmt.query([region, arn])?;
        let mut stages = versions::stages(db, region, arn)?;
        let mut seen = BTreeSet::new();
        let mut selected = Vec::new();
        let mut count = 0;
        while let Some(row) = rows.next()? {
            count += 1;
            let id: String = row.get(0)?;
            let created: i64 = row.get(1)?;
            if !versions::token(&id) || created < 0 || count > 100 {
                return Err(Error::Internal);
            }
            let labels = stages.remove(&id).unwrap_or_default();
            for label in &labels {
                if !matches!(label.as_str(), versions::CURRENT | versions::PREVIOUS)
                    || !seen.insert(label.clone())
                {
                    return Err(Error::Internal);
                }
            }
            if (!include && labels.is_empty())
                || cursor
                    .as_ref()
                    .is_some_and(|c| (created, &id) <= (c.c, &c.v))
            {
                continue;
            }
            selected.push((created, id, labels));
        }
        if !seen.contains(versions::CURRENT) || !stages.is_empty() {
            return Err(Error::Internal);
        }
        let mut out = json!(&m.identity);
        if selected.len() > self.limit {
            selected.truncate(self.limit);
            let (created, id, _) = selected.last().ok_or(Error::Internal)?;
            out["NextToken"] = json!(encode(
                db,
                &VersionCursor {
                    d: "secret-versions-v1".into(),
                    r: region.into(),
                    a: arn.into(),
                    i: include,
                    c: *created,
                    v: id.clone(),
                    e: self.now.checked_add(DAY).ok_or(Error::Internal)?
                }
            )?);
        }
        out["Versions"] = Value::Array(
            selected
                .into_iter()
                .map(|(created, id, labels)| {
                    let mut v = json!({"VersionId":id,"CreatedDate":created as f64/1000.});
                    if !labels.is_empty() {
                        v["VersionStages"] = json!(labels)
                    }
                    v
                })
                .collect(),
        );
        Ok(out)
    }
}
