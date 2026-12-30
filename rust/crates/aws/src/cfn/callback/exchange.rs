use super::*;
use crate::parameters::wire::{Fields, normalize};
use constant_time_eq::constant_time_eq;
use rusqlite::OptionalExtension;
use std::collections::BTreeMap;

const OK: &[u8] = br#"{"result":{}}"#;
const SCOPE: &[u8] =
    br#"{"error":{"code":"InvalidCallback","message":"Invalid callback scope or request."}}"#;
const INVALID: &[u8] =
    br#"{"error":{"code":"InvalidCallback","message":"Invalid custom resource response."}}"#;
const CLOSED: &[u8] =
    br#"{"error":{"code":"CallbackClosed","message":"The callback is no longer pending."}}"#;

type Object<'a> = BTreeMap<String, &'a str>;
fn object<'a>(raw: &'a [u8], allowed: &[&str]) -> Option<Object<'a>> {
    // Reject invalid UTF-8 and unpaired escapes instead of replacing them.
    if normalize(raw).as_ref() != raw {
        return None;
    }
    let Fields(fields) = serde_json::from_slice(raw).ok()?;
    let mut map = BTreeMap::new();
    for (key, value) in fields {
        if !allowed.contains(&key.as_str()) || map.insert(key, value.get()).is_some() {
            return None;
        }
    }
    Some(map)
}
fn text(obj: &Object<'_>, key: &str) -> Option<String> {
    serde_json::from_str(obj.get(key)?).ok()
}

fn service(body: &[u8]) -> Option<String> {
    let data = normalize(body);
    let mut service = String::new();
    if let Some(Fields(fields)) = serde_json::from_slice(&data).ok()? {
        for (key, value) in fields {
            if key.eq_ignore_ascii_case("service") && value.get() != "null" {
                service = serde_json::from_str(value.get()).ok()?;
            }
        }
    }
    Some(service)
}

impl Sink {
    pub fn response_url(&self) -> &str {
        &self.url
    }

    /// None forwards the original frame to the provider's saved-role exchange.
    /// Call only while the enclosing invocation remains active.
    pub fn exchange(
        &self,
        db: &Connection,
        host: &dyn Host,
        body: &[u8],
    ) -> Result<Option<Vec<u8>>> {
        match service(body).as_deref() {
            Some("http") => {
                if let Some(call) = guest::read(body, &self.host) {
                    return self.put(db, host, call).map(Some);
                }
                return Ok(None);
            }
            Some("cfnresponse") | None => {}
            Some(_) => return Ok(None),
        }
        let Some(fields) = object(body, &["service", "operation", "responseURL", "response"])
            .filter(|fields| {
                text(fields, "service").as_deref() == Some("cfnresponse")
                    && text(fields, "operation").as_deref() == Some("Send")
                    && text(fields, "responseURL")
                        .is_some_and(|url| constant_time_eq(url.as_bytes(), self.url.as_bytes()))
            })
        else {
            return Ok(Some(SCOPE.to_vec()));
        };
        let raw = fields.get("response").unwrap_or(&"").as_bytes();
        let Some(state) = self.validate(raw) else {
            return Ok(Some(INVALID.to_vec()));
        };
        Ok(Some(
            if self.accept(db, host, state, raw)? {
                OK
            } else {
                CLOSED
            }
            .to_vec(),
        ))
    }

    fn put(&self, db: &Connection, host: &dyn Host, call: guest::Call) -> Result<Vec<u8>> {
        let guest::Call::Send {
            method, uri, body, ..
        } = call
        else {
            return Ok(OK.to_vec());
        };
        let url = format!("https://{}{uri}", self.host);
        let answer = |code, msg| guest::answer(&method, code, msg);
        if method != "PUT" || !constant_time_eq(url.as_bytes(), self.url.as_bytes()) {
            return Ok(answer(403, "Not the ResponseURL of this request."));
        }
        let Some(state) = self.validate(&body) else {
            return Ok(answer(400, "Invalid custom resource response."));
        };
        if self.accept(db, host, state, &body)? {
            Ok(answer(200, ""))
        } else {
            Ok(answer(403, "The callback is no longer pending."))
        }
    }

    fn validate(&self, body: &[u8]) -> Option<&'static str> {
        if body.len() > 4096 {
            return None;
        }
        let fields = object(
            body,
            &[
                "Status",
                "Reason",
                "StackId",
                "RequestId",
                "LogicalResourceId",
                "PhysicalResourceId",
                "Data",
                "NoEcho",
            ],
        )?;
        let request = &self.request;
        if text(&fields, "StackId")? != request.reference.stack_id
            || text(&fields, "RequestId")? != request.reference.request_id
            || text(&fields, "LogicalResourceId")? != request.logical_id
            || !physical(&text(&fields, "PhysicalResourceId")?)
        {
            return None;
        }
        let reason = match fields.get("Reason").copied() {
            None | Some("null") => String::new(),
            Some(_) => text(&fields, "Reason")?,
        };
        if fields
            .get("Data")
            .is_some_and(|s| *s != "null" && !s.starts_with('{'))
            || !matches!(fields.get("NoEcho").copied(), None | Some("true" | "false"))
        {
            return None;
        }
        match text(&fields, "Status")?.as_str() {
            SUCCEEDED => Some(SUCCEEDED),
            FAILED if !reason.trim().is_empty() => Some(FAILED),
            _ => None,
        }
    }

    // A delayed delivery must sample time only after obtaining the writer.
    // A late response commits expiry without persisting any response bytes.
    fn accept(
        &self,
        db: &Connection,
        host: &dyn Host,
        state: &str,
        response: &[u8],
    ) -> Result<bool> {
        let tx = Transaction::new_unchecked(db, TransactionBehavior::Immediate)?;
        let now = now(host)?;
        let r = &self.request.reference;
        let result: Option<String> = tx
            .query_row(
                "UPDATE aws_cfn_custom_callbacks
            SET state=CASE WHEN deadline<=?1 THEN ?2 ELSE ?3 END,
                response=CASE WHEN deadline<=?1 THEN NULL ELSE ?4 END
            WHERE stack_id=?5 AND request_id=?6 AND invocation_id=?7 AND nonce_hash=?8 AND state=?9
            RETURNING state",
                params![
                    now,
                    EXPIRED,
                    state,
                    response,
                    r.stack_id,
                    r.request_id,
                    r.invocation_id,
                    self.digest.as_slice(),
                    PENDING
                ],
                |row| row.get(0),
            )
            .optional()?;
        let Some(stored) = result else {
            return Ok(false);
        };
        tx.commit()?;
        Ok(stored != EXPIRED)
    }
}
