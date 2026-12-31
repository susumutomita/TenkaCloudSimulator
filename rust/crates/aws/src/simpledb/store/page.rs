//! Cursors are bound to a single simulator, operation and request scope.
use super::super::item_xml;
use super::*;
use base64::{
    Engine,
    engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD as URL},
};
use hmac::{Hmac, KeyInit, Mac};
use rules::Plan;
use rusqlite::params_from_iter;
use serde::{Deserialize, Serialize};
use sha2::Sha256;
use std::time::Duration;

const BAD: &str = "InvalidNextToken";
const SELECT: &[u8] = b"SimpleDB:Select:v1\0";
const BODY: usize = 1_000_000 - 8192;
const SCAN: usize = 128;

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Cursor {
    account: String,
    region: String,
    after: String,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct SelectCursor {
    query: String,
    after: String,
}

impl Store<'_> {
    fn mac(&self, purpose: &[u8], payload: &[u8]) -> Result<Hmac<Sha256>> {
        let mut mac = Hmac::<Sha256>::new_from_slice(self.key).map_err(|_| INTERNAL)?;
        mac.update(purpose);
        mac.update(payload);
        Ok(mac)
    }
    fn sign(&self, cursor: &impl Serialize, purpose: &[u8]) -> Result<String> {
        let payload = encode(cursor);
        let signature = self
            .mac(purpose, payload.as_bytes())?
            .finalize()
            .into_bytes();
        Ok(format!("{}.{}", URL.encode(payload), URL.encode(signature)))
    }
    fn open<T: serde::de::DeserializeOwned>(&self, token: &str, purpose: &[u8]) -> Result<T> {
        if token.len() > 8192 || token.contains(['\r', '\n']) {
            return Err(BAD);
        }
        let (raw, signature) = token.split_once('.').ok_or(BAD)?;
        let bytes = URL.decode(raw).map_err(|_| BAD)?;
        let signature = URL.decode(signature).map_err(|_| BAD)?;
        self.mac(purpose, &bytes)?
            .verify_slice(&signature)
            .map_err(|_| BAD)?;
        serde_json::from_slice(&bytes).map_err(|_| BAD)
    }
    pub(crate) fn list(&self, limit: i64, token: &str) -> Result<(Vec<String>, String)> {
        rules::scope(self.account, self.region)?;
        let limit = match limit {
            0 => 100,
            1..=100 => limit,
            _ => return Err(INVALID),
        };
        let mut after = String::new();
        if !token.is_empty() {
            let c: Cursor = self.open(token, b"")?;
            if c.account != self.account || c.region != self.region || !rules::domain_name(&c.after)
            {
                return Err(BAD);
            }
            after = c.after;
        }
        let mut query = self
            .db
            .prepare(
                "SELECT name FROM aws_simpledb_domains
            WHERE account=? AND region=? AND name>? ORDER BY name LIMIT ?",
            )
            .map_err(sql)?;
        let rows = query
            .query_map(
                rusqlite::params![self.account, self.region, after, limit + 1],
                |r| r.get::<_, String>(0),
            )
            .map_err(sql)?;
        let mut names = rows.collect::<rusqlite::Result<Vec<_>>>().map_err(sql)?;
        let mut next = String::new();
        if names.len() > limit as usize {
            names.truncate(limit as usize);
            next = self.sign(
                &Cursor {
                    account: self.account.into(),
                    region: self.region.into(),
                    after: names.last().ok_or(INTERNAL)?.clone(),
                },
                b"",
            )?;
        }
        Ok((names, next))
    }

    pub(crate) fn select(
        &self,
        host: &dyn Host,
        p: &Plan,
        expr: &str,
        consistent: bool,
        token: &str,
    ) -> Result<(Vec<String>, String)> {
        let started = host.elapsed();
        let check_time = || {
            if host.elapsed().saturating_sub(started) >= Duration::from_secs(5) {
                Err("QueryTimeout")
            } else {
                Ok(())
            }
        };
        let scope = encode(&[
            self.account,
            self.region,
            expr,
            if consistent { "true" } else { "false" },
        ]);
        let query = crate::sdk::digest_text(scope.as_bytes());
        let mut after = String::new();
        if !token.is_empty() {
            let c: SelectCursor = self.open(token, SELECT)?;
            after =
                String::from_utf8(STANDARD.decode(c.after).map_err(|_| BAD)?).map_err(|_| BAD)?;
            if c.query != query || !rules::valid_text(&after, false) {
                return Err(BAD);
            }
        }
        self.require(&p.domain)?;
        let read_attributes = !p.names_only || !p.attr.is_empty();
        let columns = if read_attributes {
            "name,attributes"
        } else {
            "name,''"
        };
        let mut stmt = format!(
            "SELECT {columns} FROM aws_simpledb_items WHERE account=? AND region=? AND domain=?"
        );
        let mut args = vec![self.account, self.region, p.domain.as_str()];
        if !p.name_op.is_empty() {
            stmt.push_str(match p.name_op {
                "=" => " AND name=?",
                "<" => " AND name<?",
                "<=" => " AND name<=?",
                ">" => " AND name>?",
                ">=" => " AND name>=?",
                _ => return Err(INTERNAL),
            });
            args.push(&p.value);
        }
        if !token.is_empty() {
            stmt.push_str(if p.desc { " AND name<?" } else { " AND name>?" });
            args.push(&after);
        }
        let order = if p.desc { "DESC" } else { "ASC" };
        stmt.push_str(&format!(" ORDER BY name {order} LIMIT {}", SCAN + 1));
        let mut prepared = self.db.prepare(&stmt).map_err(sql)?;
        let mut rows = prepared.query(params_from_iter(args)).map_err(sql)?;
        let mut items = Vec::new();
        let mut size = 0;
        let mut read = 0;
        let mut consumed = 0;
        let mut more = false;
        while let Some(row) = rows.next().map_err(sql)? {
            check_time()?;
            if consumed >= SCAN || read >= 1 << 20 {
                more = true;
                break;
            }
            let name: String = row.get(0).map_err(sql)?;
            let raw: String = row.get(1).map_err(sql)?;
            let mut attrs: Attributes = if read_attributes {
                serde_json::from_str(&raw).map_err(|_| INTERNAL)?
            } else {
                Attributes::new()
            };
            // Nonmatching rows consume the scan budget and move the cursor.
            // The first matching row not returned must stay on the next page.
            if p.attr.is_empty() || attrs.get(&p.attr).is_some_and(|vs| vs.contains(&p.value)) {
                if items.len() == p.limit {
                    more = true;
                    break;
                }
                if p.names_only {
                    attrs.clear();
                }
                let wire = item_xml(&name, &attrs);
                if wire.len() > BODY && items.is_empty() {
                    return Err("ItemTooLargeForSelect");
                }
                if size + wire.len() > BODY {
                    more = true;
                    break;
                }
                size += wire.len();
                items.push(wire);
            }
            read += raw.len();
            consumed += 1;
            after = name;
        }
        check_time()?;
        let next = if more {
            self.sign(
                &SelectCursor {
                    query,
                    after: STANDARD.encode(after),
                },
                SELECT,
            )?
        } else {
            String::new()
        };
        Ok((items, next))
    }
}
