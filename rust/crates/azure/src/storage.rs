//! Azure Queue and Table under the host's authenticated provider mount.
mod queue;
mod table;
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_core::Host;
use tenka_sim_rules::azure::{ACCOUNT, ENV, OWNER, queue_table::*};

type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;
type Query = BTreeMap<String, String>;
#[derive(Clone, Copy, Debug)]
struct Error(u16, &'static str);
type Result<T> = std::result::Result<T, Error>;
const INTERNAL: Error = Error(500, "InternalError");
const QUERY: Error = Error(400, "InvalidQueryParameterValue");
const HEADER: Error = Error(400, "InvalidHeaderValue");
const UNSUPPORTED: Error = Error(501, "NotImplemented");
const QUOTA: Error = Error(409, "QuotaExceeded");
const MISSING: Error = Error(404, "ResourceNotFound");
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        INTERNAL
    }
}
fn one(n: usize) -> Result<()> {
    if n == 1 { Ok(()) } else { Err(INTERNAL) }
}
fn empty(code: u16) -> Reply {
    Response::builder().status(code).body(vec![]).unwrap()
}
fn header<'a>(r: &'a Input, k: &str) -> Result<Option<&'a str>> {
    let mut all = r.headers().get_all(k).iter();
    let v = all
        .next()
        .map(|v| v.to_str().map_err(|_| HEADER))
        .transpose()?;
    if all.next().is_some() {
        return Err(HEADER);
    }
    Ok(v)
}
fn decode(s: &str) -> Result<String> {
    if s.match_indices('%').any(|(i, _)| {
        !s.as_bytes()
            .get(i + 1..i + 3)
            .is_some_and(|b| b.iter().all(u8::is_ascii_hexdigit))
    }) {
        return Err(QUERY);
    }
    percent_encoding::percent_decode_str(s)
        .decode_utf8()
        .map(|s| s.into_owned())
        .map_err(|_| QUERY)
}

fn query(raw: &str) -> Result<Query> {
    if raw.contains(';') {
        return Err(QUERY);
    }
    decode(raw)?;
    let mut q = Query::new();
    for (k, v) in form_urlencoded::parse(raw.as_bytes()) {
        if q.insert(k.into_owned(), v.into_owned()).is_some() {
            return Err(QUERY);
        }
    }
    Ok(q)
}
#[derive(Clone, Copy)]
pub enum Service {
    Queue,
    Table,
}
impl Service {
    fn version(self) -> &'static str {
        match self {
            Self::Queue => "2023-11-03",
            Self::Table => "2019-02-02",
        }
    }
    pub fn capabilities(self) -> Value {
        let (name, ops) = match self {
            Self::Queue => ("azure-queue", queue::OPS),
            Self::Table => ("azure-table", table::OPS),
        };
        json!({"endpoint":format!("/_simulator/providers/{name}/{ACCOUNT}"),"account":ACCOUNT,"apiVersion":self.version(),"operations":ops,"availability":"partial","authorization":"Configured local owner only"})
    }
    pub fn handle(self, db: &mut Connection, host: &dyn Host, actor: &str, r: &Input) -> Reply {
        let result = (|| -> Result<Reply> {
            if actor != OWNER {
                return Err(Error(403, "AuthorizationFailure"));
            }
            if header(r, "x-ms-version")? != Some(self.version()) {
                return Err(HEADER);
            }
            let (scope, limit) = match self {
                Self::Queue => ("azure_queue_scope", 512 << 10),
                Self::Table => ("azure_table_scope", 4 << 20),
            };
            if r.body().len() > limit {
                return Err(Error(413, "RequestBodyTooLarge"));
            }
            let (account, path) = r
                .uri()
                .path()
                .strip_prefix('/')
                .and_then(|s| s.split_once('/'))
                .ok_or(MISSING)?;
            if account != ACCOUNT {
                return Err(MISSING);
            }
            let q = query(r.uri().query().unwrap_or_default())?;
            let tx = db.transaction()?;
            let bound: bool = tx.query_row(
                &format!(
                    "SELECT EXISTS(SELECT 1 FROM {scope}
                    WHERE singleton=1 AND account=? AND environment=? AND owner=?)"
                ),
                [ACCOUNT, ENV, OWNER],
                |row| row.get(0),
            )?;
            if !bound {
                return Err(INTERNAL);
            }
            let out = match self {
                Self::Queue => queue::serve(&tx, host, r, &decode(path)?, q)?,
                Self::Table if path == "$batch" && r.method() == "POST" => {
                    let (answer, commit) = table::batch::run(&tx, host, r, q)?;
                    if !commit {
                        tx.rollback()?;
                        return Ok(answer);
                    }
                    answer
                }
                Self::Table => table::serve(&tx, host, r, path, q, None)?,
            };
            tx.commit()?;
            Ok(out)
        })();
        let mut out = result.unwrap_or_else(|Error(status, code)| match self {
            Self::Queue => queue::xml(
                status,
                format!("<Error><Code>{code}</Code><Message>{code}</Message></Error>"),
            ),
            Self::Table => Response::builder()
                .status(status)
                .header("content-type", "application/json")
                .header("x-ms-error-code", code)
                .body(
                    json!({"odata.error":{"code":code,"message":{"lang":"en-US","value":code}}})
                        .to_string()
                        .into_bytes(),
                )
                .unwrap(),
        });
        out.headers_mut().insert(
            "x-ms-version",
            http::HeaderValue::from_static(self.version()),
        );
        out
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{cell::Cell, time::Duration};
    use tenka_sim_core::Task;

    #[derive(Default)]
    struct Fixture(Cell<u8>);
    impl Host for Fixture {
        fn unix_millis(&self) -> i64 {
            1_800_000_000_000
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
            self.0.set(self.0.get() + 1);
            bytes.fill(self.0.get());
            Ok(())
        }
        fn sleep(&self, _: Duration) -> Task {
            unreachable!()
        }
        fn spawn(&self, _: Task) {
            unreachable!()
        }
        fn log(&self, _: &str) {}
    }
    fn fixture(service: Service) -> impl FnMut(&str, &str, &str, Option<&str>, u16) -> Reply {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute_batch("PRAGMA foreign_keys=ON").unwrap();
        db.execute_batch(include_str!("../../../generated/schema/default.sql"))
            .unwrap();
        let host = Fixture::default();
        let tx = db.transaction().unwrap();
        crate::schema::bind(&tx, &host).unwrap();
        tx.commit().unwrap();
        move |method, path, body, etag, want| {
            let mut request = Request::builder()
                .method(method)
                .uri(format!("/{ACCOUNT}/{path}"))
                .header("x-ms-version", service.version())
                .header("host", "localhost")
                .header(
                    "content-type",
                    match service {
                        Service::Queue => "application/xml",
                        Service::Table if path == "$batch" => "multipart/mixed; boundary=batch",
                        Service::Table => "application/json",
                    },
                );
            if let Some(tag) = etag {
                request = request.header("if-match", tag);
            }
            let r = request.body(body.as_bytes().to_vec()).unwrap();
            assert_eq!(service.handle(&mut db, &host, "other", &r).status(), 403);
            let reply = service.handle(&mut db, &host, OWNER, &r);
            assert_eq!(reply.status(), want, "{method} {path}");
            reply
        }
    }
    #[test]
    fn message_update_rotates_receipt_without_dequeuing() {
        let mut send = fixture(Service::Queue);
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
    #[test]
    fn stale_and_invalid_merges_preserve_the_entity_and_tag() {
        let mut send = fixture(Service::Table);
        send("POST", "Tables", r#"{"TableName":"Items"}"#, None, 201);
        let path = "Items(PartitionKey='p',RowKey='1')";
        send("PUT", path, r#"{"Count":1}"#, None, 204);
        let first = send("GET", path, "", None, 200);
        let old = first.headers()["etag"].to_str().unwrap();
        let update = send("PATCH", path, r#"{"Count":2}"#, Some(old), 204);
        let tag = update.headers()["etag"].to_str().unwrap();
        send("DELETE", path, "", Some(old), 412);
        send("PATCH", path, r#"{"Count":3,"Count":4}"#, Some(tag), 400);
        let read = send("GET", path, "", None, 200);
        assert_eq!(read.headers()["etag"], tag);
        assert_eq!(
            serde_json::from_slice::<Value>(read.body()).unwrap()["Count"],
            2
        );
    }
    #[test]
    fn changeset_returns_only_the_failed_operation_and_rolls_back() {
        let mut send = fixture(Service::Table);
        send("POST", "Tables", r#"{"TableName":"Items"}"#, None, 201);
        let batch = |rows: &[&str]| {
            let mut data =
                String::from("--batch\r\nContent-Type: multipart/mixed; boundary=changes\r\n\r\n");
            for (i, row) in rows.iter().enumerate() {
                let entity = json!({"PartitionKey":"p","RowKey":row,"N":i,"Active":true});
                data.push_str(&format!("--changes\r\nContent-Type: application/http\r\nContent-ID: {i}\r\n\r\nPOST Items HTTP/1.1\r\nContent-Type: application/json\r\n\r\n{entity}\r\n"));
            }
            data + "--changes--\r\n\r\n--batch--\r\n"
        };
        let ok = send("POST", "$batch", &batch(&["a", "b"]), None, 202);
        assert_eq!(
            std::str::from_utf8(ok.body())
                .unwrap()
                .matches("201 Created")
                .count(),
            2
        );
        let failed = send("POST", "$batch", &batch(&["c", "b"]), None, 202);
        let mime = std::str::from_utf8(failed.body()).unwrap();
        assert_eq!(mime.matches("HTTP/1.1").count(), 1);
        assert!(
            mime.contains("409 Conflict")
                && mime.contains("Content-Id: 1")
                && mime.contains("1:EntityAlreadyExists")
        );
        send("GET", "Items(PartitionKey='p',RowKey='c')", "", None, 404);
        let reply = send(
            "GET",
            "Items()?$filter=Active%20and%200%20lt%20N&$select=RowKey",
            "",
            None,
            200,
        );
        let rows = serde_json::from_slice::<Value>(reply.body()).unwrap();
        assert_eq!(rows["value"].as_array().unwrap().len(), 1);
        assert_eq!(rows["value"][0]["RowKey"], "b");
    }
}
