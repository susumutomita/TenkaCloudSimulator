//! Azure Queue Storage for the configured local owner.
use crate::storage::*;
use http::Response;
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::time::{Duration, UNIX_EPOCH};
use tenka_sim_core::Host;
use tenka_sim_core::id::random_hex;
use tenka_sim_rules::azure::{ACCOUNT, queue::*};
const OPS: &[&str] = &[
    "CreateQueue",
    "DeleteQueue",
    "PutMessage",
    "PeekMessages",
    "GetMessages",
    "UpdateMessage",
    "DeleteMessage",
    "ClearMessages",
];
const SERVICE: Service = Service {
    version: "2023-11-03",
    wrong_version: HEADER,
    scope: "azure_queue_scope",
    limit: 512 << 10,
};
pub fn capabilities() -> Value {
    json!({
        "service": "Queue Storage", "account": ACCOUNT, "apiVersion": SERVICE.version,
        "endpoint": format!("/_simulator/providers/azure-queue/{ACCOUNT}"),
        "operations": OPS,
        "authorization": "Local configured account owner only; not Azure RBAC",
        "unsupported": ["Azure credentials/Entra/SharedKey/SAS", "queue metadata", "list queues"]
    })
}
pub fn handle(db: &mut Connection, host: &dyn Host, actor: &str, r: &Input) -> Reply {
    let result = admit(db, actor, r, &SERVICE, |tx, path, q| {
        Ok((serve(tx, host, r, &decode(path)?, q)?, true))
    });
    let mut out = result.unwrap_or_else(|Error { status, code, .. }| {
        let text = if status == 500 {
            "Local storage operation failed"
        } else {
            code
        };
        xml(
            status,
            format!("<Error><Code>{code}</Code><Message>{text}</Message></Error>"),
        )
    });
    out.headers_mut().insert(
        "x-ms-version",
        http::HeaderValue::from_static(SERVICE.version),
    );
    out
}
const XML: Error = refuse(400, "InvalidXmlDocument");
const REQUIRED: Error = refuse(400, "MissingRequiredQueryParameter");
const ABSENT: Error = refuse(404, "MessageNotFound");
fn xml(status: u16, body: String) -> Reply {
    Response::builder()
        .status(status)
        .header("content-type", "application/xml")
        .body(format!("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n{body}").into_bytes())
        .unwrap()
}
fn payload(body: &[u8]) -> Result<String> {
    let input = std::str::from_utf8(body).map_err(|_| XML)?;
    if input.contains("<!DOCTYPE") {
        return Err(XML);
    }
    let doc = roxmltree::Document::parse(input).map_err(|_| XML)?;
    let root = doc.root_element();
    let mut nodes = root.children().filter(|n| n.is_element());
    let text = nodes.next().ok_or(XML)?;
    if nodes.next().is_some()
        || !root.has_tag_name("QueueMessage")
        || !text.has_tag_name("MessageText")
        || root
            .children()
            .any(|n| n.is_text() && !n.text().unwrap_or_default().trim().is_empty())
        || doc.descendants().any(|n| {
            n.is_pi()
                || n.is_element()
                    && (n.attributes().len() != 0
                        || n.namespaces().next().is_some()
                        || n != root && n != text)
        })
    {
        return Err(XML);
    }
    let s = text
        .children()
        .filter(|n| n.is_text())
        .filter_map(|n| n.text())
        .collect::<String>();
    if s.len() > 65536 {
        return Err(refuse(400, "RequestBodyTooLarge"));
    }
    Ok(s)
}
fn stamp(n: i64) -> Result<String> {
    if !(0..=253402300799).contains(&n) {
        return Err(INTERNAL);
    }
    Ok(httpdate::fmt_http_date(
        UNIX_EPOCH + Duration::from_secs(n as u64),
    ))
}
fn number(q: &Query, k: &str, default: i64, min: i64, max: i64) -> Result<i64> {
    q.get(k).map_or(Ok(default), |s| {
        s.parse()
            .ok()
            .filter(|v| *v >= min && *v <= max)
            .ok_or(QUERY)
    })
}
fn receipt(host: &dyn Host) -> Result<String> {
    random_hex::<24>(host).map_err(|_| INTERNAL)
}
#[derive(PartialEq)]
struct Message {
    id: String,
    text: String,
    receipt: String,
    inserted: i64,
    expires: i64,
    visible: i64,
    count: i64,
}
const READ: &str = "SELECT id,text,receipt,inserted,expires,visible,dequeues FROM azure_queue_messages WHERE queue=? ";
impl Message {
    fn read(r: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            id: r.get(0)?,
            text: r.get(1)?,
            receipt: r.get(2)?,
            inserted: r.get(3)?,
            expires: r.get(4)?,
            visible: r.get(5)?,
            count: r.get(6)?,
        })
    }
    fn get(tx: &Transaction<'_>, name: &str, id: &str) -> Result<Option<Self>> {
        Ok(tx
            .query_row(&format!("{READ} AND id=?"), [name, id], Self::read)
            .optional()?)
    }
    fn save(&self, tx: &Transaction<'_>, name: &str, create: bool) -> Result<()> {
        if create {
            one(tx.execute("INSERT INTO azure_queue_messages(queue,id,text,inserted,expires,visible,receipt,dequeues) VALUES(?,?,?,?,?,?,?,0)",params![name,self.id,self.text,self.inserted,self.expires,self.visible,self.receipt])?)?;
        } else {
            one(tx.execute("UPDATE azure_queue_messages SET text=?,visible=?,receipt=?,dequeues=? WHERE queue=? AND id=?",params![self.text,self.visible,self.receipt,self.count,name,self.id])?)?;
        }
        if Self::get(tx, name, &self.id)?.as_ref() != Some(self) {
            return Err(INTERNAL);
        }
        Ok(())
    }
    fn wire(&self, body: bool, show: bool) -> Result<String> {
        let mut s = format!(
            "<QueueMessage><MessageId>{}</MessageId><InsertionTime>{}</InsertionTime><ExpirationTime>{}</ExpirationTime>",
            escape(&self.id),
            stamp(self.inserted)?,
            stamp(self.expires)?
        );
        if show {
            s.push_str(&format!(
                "<PopReceipt>{}</PopReceipt><TimeNextVisible>{}</TimeNextVisible>",
                escape(&self.receipt),
                stamp(self.visible)?
            ));
        }
        if body {
            s.push_str(&format!(
                "<MessageText>{}</MessageText><DequeueCount>{}</DequeueCount>",
                escape(&self.text),
                self.count
            ));
        }
        Ok(s + "</QueueMessage>")
    }
}
fn escape(s: &str) -> String {
    s.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&#34;")
        .replace('\'', "&#39;")
        .replace('\r', "&#xD;")
        .replace('\n', "&#xA;")
        .replace('\t', "&#x9;")
}
fn remove(tx: &Transaction<'_>, name: Option<&str>, until: Option<i64>) -> Result<()> {
    let filter = "(?1 IS NULL OR queue=?1) AND (?2 IS NULL OR expires<=?2)";
    let count = || {
        tx.query_row(
            &format!("SELECT count(*) FROM azure_queue_messages WHERE {filter}"),
            params![name, until],
            |r| r.get::<_, u32>(0).map(|n| n as usize),
        )
    };
    let before = count()?;
    if tx.execute(
        &format!("DELETE FROM azure_queue_messages WHERE {filter}"),
        params![name, until],
    )? != before
        || count()? != 0
    {
        return Err(INTERNAL);
    }
    Ok(())
}
fn budget(tx: &Transaction<'_>, old: Option<usize>, new: usize) -> Result<()> {
    let (n, size): (i64, i64) = tx.query_row(
        "SELECT count(*),coalesce(sum(length(CAST(text AS BLOB))),0) FROM azure_queue_messages",
        [],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if (old.is_none() && n >= 10000) || size - old.unwrap_or(0) as i64 + new as i64 > 32 << 20 {
        return Err(QUOTA);
    }
    Ok(())
}
fn serve(tx: &Transaction<'_>, host: &dyn Host, r: &Input, path: &str, q: Query) -> Result<Reply> {
    if r.headers()
        .keys()
        .any(|k| k.as_str().starts_with("x-ms-meta-"))
    {
        return Err(UNSUPPORTED);
    }
    let p = path.split('/').collect::<Vec<_>>();
    let name = p[0];
    if !queue_name(name) {
        return Err(refuse(400, "InvalidResourceName"));
    }
    let method = r.method().as_str();
    let allowed: &[&str] = match (p.as_slice(), method) {
        ([_], "PUT" | "DELETE") | ([_, "messages"], "DELETE") => &[],
        ([_, "messages"], "POST") => &["visibilitytimeout", "messagettl"],
        ([_, "messages"], "GET") => &["peekonly", "numofmessages", "visibilitytimeout"],
        ([_, "messages", _], "PUT") => &["visibilitytimeout", "popreceipt"],
        ([_, "messages", _], "DELETE") => &["popreceipt"],
        _ => return Err(UNSUPPORTED),
    };
    if q.keys().any(|k| !allowed.contains(&k.as_str())) {
        return Err(UNSUPPORTED);
    }
    let exists = || {
        tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM azure_queues WHERE name=?)",
            [name],
            |r| r.get::<_, bool>(0),
        )
    };
    if p.len() == 1 && method == "PUT" {
        if exists()? {
            return Ok(empty(204));
        }
        if tx.query_row("SELECT count(*)>=1000 FROM azure_queues", [], |r| {
            r.get::<_, bool>(0)
        })? {
            return Err(QUOTA);
        }
        one(tx.execute("INSERT INTO azure_queues VALUES(?)", [name])?)?;
        if !exists()? {
            return Err(INTERNAL);
        }
        return Ok(empty(201));
    }
    if !exists()? {
        return Err(refuse(404, "QueueNotFound"));
    }
    if p.len() == 1 {
        one(tx.execute("DELETE FROM azure_queues WHERE name=?", [name])?)?;
        if exists()?
            || tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM azure_queue_messages WHERE queue=?)",
                [name],
                |r| r.get::<_, bool>(0),
            )?
        {
            return Err(INTERNAL);
        }
        return Ok(empty(204));
    }
    let now = host.unix_millis() / 1000;
    let text = if method == "POST" || method == "PUT" && !r.body().is_empty() {
        Some(payload(r.body())?)
    } else {
        None
    };
    remove(tx, text.is_none().then_some(name), Some(now))?;
    if let [_, "messages", id] = p.as_slice() {
        let token = q
            .get("popreceipt")
            .filter(|s| !s.is_empty())
            .ok_or(REQUIRED)?;
        let mut m = Message::get(tx, name, id)?
            .filter(|m| m.expires > now)
            .ok_or(ABSENT)?;
        if *token != m.receipt {
            return Err(refuse(400, "PopReceiptMismatch"));
        }
        if method == "DELETE" {
            one(tx.execute(
                "DELETE FROM azure_queue_messages WHERE queue=? AND id=?",
                [name, &m.id],
            )?)?;
            if Message::get(tx, name, &m.id)?.is_some() {
                return Err(INTERNAL);
            }
            return Ok(empty(204));
        }
        if !q.contains_key("visibilitytimeout") {
            return Err(REQUIRED);
        }
        m.visible = now + number(&q, "visibilitytimeout", 0, 0, WEEK)?;
        if m.visible > m.expires {
            return Err(QUERY);
        }
        if let Some(value) = text {
            budget(tx, Some(m.text.len()), value.len())?;
            m.text = value;
        }
        m.receipt = receipt(host)?;
        m.save(tx, name, false)?;
        return Response::builder()
            .status(204)
            .header("x-ms-popreceipt", m.receipt)
            .header("x-ms-time-next-visible", stamp(m.visible)?)
            .body(vec![])
            .map_err(|_| INTERNAL);
    }
    if method == "DELETE" {
        remove(tx, Some(name), None)?;
        return Ok(empty(204));
    }
    let mut body = String::from("<QueueMessagesList>");
    if let Some(text) = text {
        let ttl = number(&q, "messagettl", WEEK, -1, WEEK)?;
        let delay = number(&q, "visibilitytimeout", 0, 0, WEEK)?;
        let expires = expiration(now, ttl, delay).ok_or(QUERY)?;
        budget(tx, None, text.len())?;
        let m = Message {
            id: uuid(host)?,
            text,
            receipt: receipt(host)?,
            inserted: now,
            expires,
            visible: now + delay,
            count: 0,
        };
        m.save(tx, name, true)?;
        body.push_str(&m.wire(false, true)?);
    } else {
        let peek = q.contains_key("peekonly");
        if peek && (q["peekonly"] != "true" || q.contains_key("visibilitytimeout")) {
            return Err(QUERY);
        }
        let delay = number(&q, "visibilitytimeout", 30, 1, WEEK)?;
        let count = number(&q, "numofmessages", 1, 1, 32)?;
        let mut stmt = tx.prepare(&format!(
            "{READ} AND visible<=? AND expires>? ORDER BY seq LIMIT ?"
        ))?;
        let messages = stmt
            .query_map(params![name, now, now, count], Message::read)?
            .collect::<rusqlite::Result<Vec<_>>>()?;
        for mut m in messages {
            if !peek {
                m.visible = now + delay;
                m.count = m.count.checked_add(1).ok_or(INTERNAL)?;
                m.receipt = receipt(host)?;
                m.save(tx, name, false)?;
            }
            body.push_str(&m.wire(true, !peek)?);
        }
    }
    Ok(xml(
        if method == "POST" { 201 } else { 200 },
        body + "</QueueMessagesList>",
    ))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::storage::testing::fixture;

    #[test]
    fn message_update_rotates_receipt_without_dequeuing() {
        let mut send = fixture(SERVICE.version, "application/xml", handle);
        send("PUT", "jobs", "", None, 201);
        let body = "<QueueMessage><MessageText>one</MessageText></QueueMessage>";
        send("POST", "jobs/messages", body, None, 201);
        let read = send("GET", "jobs/messages", "", None, 200);
        let doc = roxmltree::Document::parse(std::str::from_utf8(read.body()).unwrap()).unwrap();
        let field = |key: &str| {
            doc.descendants()
                .find(|n| n.has_tag_name(key))
                .unwrap()
                .text()
                .unwrap()
        };
        let base = format!("jobs/messages/{}?popreceipt=", field("MessageId"));
        let old = format!("{base}{}", field("PopReceipt"));
        let updated = send(
            "PUT",
            &format!("{old}&visibilitytimeout=0"),
            &body.replace("one", "two"),
            None,
            204,
        );
        send("DELETE", &old, "", None, 400);
        let peek = send("GET", "jobs/messages?peekonly=true", "", None, 200);
        let xml = std::str::from_utf8(peek.body()).unwrap();
        assert!(
            xml.contains("<DequeueCount>1</DequeueCount>")
                && xml.contains("<MessageText>two</MessageText>")
        );
        let receipt = updated.headers()["x-ms-popreceipt"].to_str().unwrap();
        send("DELETE", &format!("{base}{receipt}"), "", None, 204);
    }
}
