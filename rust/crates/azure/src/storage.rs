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
            let raw = r.uri().query().unwrap_or_default();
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
            let tx = db.transaction()?;
            if !tx.query_row(&format!("SELECT EXISTS(SELECT 1 FROM {scope} WHERE singleton=1 AND account=? AND environment=? AND owner=?)"),[ACCOUNT,ENV,OWNER],|r|r.get::<_,bool>(0))?{return Err(INTERNAL);}
            let out = match self {
                Self::Queue => queue::serve(&tx, host, r, &decode(path)?, q)?,
                Self::Table => table::serve(&tx, host, r, path, q)?,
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
