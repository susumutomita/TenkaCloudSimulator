//! Azure Table metadata under the authenticated local provider mount.
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_core::Host;
use tenka_sim_rules::azure::{ACCOUNT, ENV, OWNER, table::table_name};

type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;
type Query = BTreeMap<String, String>;
#[derive(Clone, Copy, Debug)]
struct Error(u16, &'static str);
type Result<T> = std::result::Result<T, Error>;
const INVALID: Error = Error(400, "InvalidInput");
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

const VERSION: &str = "2019-02-02";

pub fn capabilities() -> Value {
    json!({
        "endpoint":format!("/_simulator/providers/azure-table/{ACCOUNT}"),
        "account":ACCOUNT, "apiVersion":VERSION, "availability":"partial",
        "operations":["Table_Query","Table_Create"],
        "unsupported":["$filter","entities","batch","delete"]
    })
}

pub fn handle(db: &mut Connection, host: &dyn Host, actor: &str, r: &Input) -> Reply {
    let result = (|| -> Result<Reply> {
        if actor != OWNER {
            return Err(Error(403, "AuthorizationFailure"));
        }
        if header(r, "x-ms-version")? != Some(VERSION) {
            return Err(HEADER);
        }
        if r.body().len() > 4 << 20 {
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
            "SELECT EXISTS(SELECT 1 FROM azure_table_scope
             WHERE singleton=1 AND account=? AND environment=? AND owner=?)",
            [ACCOUNT, ENV, OWNER],
            |row| row.get(0),
        )?;
        if !bound {
            return Err(INTERNAL);
        }
        let out = serve(&tx, r, path, q)?;
        tx.commit()?;
        Ok(out)
    })();
    response(host, result)
}

pub fn refused(host: &dyn Host) -> Reply {
    response(host, Err(Error(403, "AuthorizationFailure")))
}

fn response(host: &dyn Host, result: Result<Reply>) -> Reply {
    let mut out = result.unwrap_or_else(|Error(status, code)| {
        let message = match code {
            "AuthorizationFailure" => "Only the configured local Azure owner may use this account.",
            "TableAlreadyExists" => "The table specified already exists.",
            "TableNotFound" => "The table specified does not exist.",
            "QuotaExceeded" => "The account is at a limit of the simulator.",
            _ => code,
        };
        Response::builder()
            .status(status)
            .header(
                "content-type",
                "application/json;odata=minimalmetadata;streaming=true;charset=utf-8",
            )
            .header("x-ms-error-code", code)
            .body(
                json!({"odata.error":{"code":code,"message":{"lang":"en-US","value":message}}})
                    .to_string()
                    .into_bytes(),
            )
            .unwrap()
    });
    out.headers_mut()
        .insert("x-ms-version", http::HeaderValue::from_static(VERSION));

    let mut id = [0u8; 16];
    if host.random(&mut id).is_ok() {
        id[6] = (id[6] & 15) | 64;
        id[8] = (id[8] & 63) | 128;
        let n = u128::from_be_bytes(id);
        let request_id = format!(
            "{:08x}-{:04x}-{:04x}-{:04x}-{:012x}",
            n >> 96,
            (n >> 80) as u16,
            (n >> 64) as u16,
            (n >> 48) as u16,
            n & 0xffffffffffff
        );
        out.headers_mut()
            .insert("x-ms-request-id", request_id.parse().unwrap());
    }
    out
}

fn token(q: &Query, k: &str) -> Result<String> {
    let Some(s) = q.get(k) else {
        return Ok(String::new());
    };
    String::from_utf8(
        URL_SAFE_NO_PAD
            .decode(s.strip_prefix("1!").ok_or(QUERY)?)
            .map_err(|_| QUERY)?,
    )
    .map_err(|_| QUERY)
}
fn set(out: &mut Reply, k: &'static str, v: &str) -> Result<()> {
    out.headers_mut()
        .insert(k, http::HeaderValue::from_str(v).map_err(|_| INTERNAL)?);
    Ok(())
}
fn next(out: &mut Reply, k: &'static str, v: &str) -> Result<()> {
    set(out, k, &format!("1!{}", URL_SAFE_NO_PAD.encode(v)))
}
fn check_name(s: &str) -> Result<()> {
    if !(3..=63).contains(&s.len()) {
        return Err(Error(400, "OutOfRangeInput"));
    }
    if !table_name(s) || s.eq_ignore_ascii_case("tables") {
        return Err(Error(400, "InvalidResourceName"));
    }
    Ok(())
}
struct Format {
    base: String,
    level: &'static str,
    prefer: String,
}
impl Format {
    fn parse(req: &Input, q: &Query) -> Result<Self> {
        let accept = q
            .get("$format")
            .filter(|v| !v.is_empty())
            .map(String::as_str)
            .or(header(req, "accept")?)
            .unwrap_or("")
            .to_ascii_lowercase();
        let mut level = "minimalmetadata";
        if !accept.is_empty() {
            let media = accept
                .split(',')
                .map(str::trim)
                .find(|s| {
                    matches!(
                        s.split(';').next().unwrap_or_default().trim(),
                        "application/json" | "*/*" | "application/*"
                    )
                })
                .ok_or(HEADER)?;
            if tenka_sim_wire::local::form_media_type(media.as_bytes()).is_none() {
                return Err(HEADER);
            }
            for item in media.split(';').skip(1) {
                if let Some(v) = item.trim().strip_prefix("odata=") {
                    level = match v {
                        "minimalmetadata" => "minimalmetadata",
                        "nometadata" => "nometadata",
                        "fullmetadata" => "fullmetadata",
                        _ => return Err(HEADER),
                    };
                }
            }
        }
        let authority = header(req, "host")?
            .ok_or(HEADER)?
            .parse::<http::uri::Authority>()
            .map_err(|_| HEADER)?;
        if authority.as_str().contains('@')
            || !matches!(authority.host(), "127.0.0.1" | "localhost" | "[::1]")
        {
            return Err(HEADER);
        }
        Ok(Self {
            base: format!("http://{authority}/_simulator/providers/azure-table/{ACCOUNT}"),
            level,
            prefer: header(req, "prefer")?
                .unwrap_or("")
                .trim()
                .to_ascii_lowercase(),
        })
    }
    fn metadata(&self) -> bool {
        self.level != "nometadata"
    }

    fn describe(&self, name: &str) -> Value {
        let mut doc = json!({"TableName":name});
        if self.level == "fullmetadata" {
            let link = format!("Tables('{name}')");
            doc["odata.type"] = json!(format!("{ACCOUNT}.Tables"));
            doc["odata.id"] = json!(format!("{}/{link}", self.base));
            doc["odata.editLink"] = json!(link);
        }
        doc
    }
    fn answer(&self, mut doc: Value, about: &str) -> Result<Reply> {
        if self.metadata() {
            doc["odata.metadata"] = json!(format!("{}/$metadata#{about}", self.base));
        }
        Response::builder()
            .status(200)
            .header(
                "content-type",
                format!(
                    "application/json;odata={};streaming=true;charset=utf-8",
                    self.level
                ),
            )
            .body(serde_json::to_vec(&doc).map_err(|_| INTERNAL)?)
            .map_err(|_| INTERNAL)
    }

    fn single(&self, name: &str, create: bool) -> Result<Reply> {
        let mut out = if create && self.prefer == "return-no-content" {
            empty(204)
        } else {
            self.answer(self.describe(name), "Tables/@Element")?
        };
        if create {
            let url = format!("{}/Tables('{name}')", self.base);
            if out.status() == 204 {
                set(&mut out, "dataserviceid", &url)?;
            } else {
                *out.status_mut() = http::StatusCode::CREATED;
            }
            set(&mut out, "location", &url)?;
            if matches!(self.prefer.as_str(), "return-content" | "return-no-content") {
                set(&mut out, "preference-applied", &self.prefer)?;
            }
        }
        Ok(out)
    }
}
fn top(q: &Query) -> Result<usize> {
    let n = q
        .get("$top")
        .map_or(Ok(1000), |s| s.parse::<i64>().map_err(|_| QUERY))?;
    if !(1..=1000).contains(&n) {
        return Err(Error(400, "OutOfRangeQueryParameterValue"));
    }
    Ok(n as usize)
}
fn tables(tx: &Transaction<'_>, fmt: &Format, q: &Query) -> Result<Reply> {
    let limit = top(q)?;

    // TableName is the only projected property, including for a wildcard.
    if !matches!(
        q.get("$select").map(|v| v.trim()),
        None | Some("" | "*" | "TableName")
    ) {
        return Err(INVALID);
    }
    let mut stmt = tx.prepare("SELECT name FROM azure_tables WHERE name>=? ORDER BY name")?;
    let mut page = vec![];
    let mut more = None;
    for row in stmt.query_map([token(q, "NextTableName")?], |r| r.get::<_, String>(0))? {
        let name = row?;
        if page.len() == limit {
            more = Some(name);
            break;
        }
        page.push(fmt.describe(&name));
    }
    let mut out = fmt.answer(json!({"value":page}), "Tables")?;
    if let Some(key) = more {
        next(&mut out, "x-ms-continuation-nexttablename", &key)?;
    }
    Ok(out)
}

#[derive(serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct Create {
    #[serde(rename = "TableName")]
    name: String,
    #[serde(rename = "odata.type", default)]
    _kind: String,
}

fn serve(tx: &Transaction<'_>, r: &Input, path: &str, q: Query) -> Result<Reply> {
    if path.is_empty()
        || path == "$batch"
        || q.contains_key("comp")
        || q.contains_key("restype")
        || r.headers().contains_key("x-http-method")
    {
        return Err(UNSUPPORTED);
    }
    if path.contains('/') {
        return Err(Error(400, "InvalidUri"));
    }
    let path = decode(path)?;
    let (name, tail) = path.split_at(path.find('(').unwrap_or(path.len()));
    let collection = matches!(tail, "" | "()");
    let tables_route = name.eq_ignore_ascii_case("tables");
    let method = r.method().as_str();

    if !tables_route || !(method == "GET" || (method == "POST" && collection)) {
        return Err(UNSUPPORTED);
    }
    if header(r, "if-match")?.is_some() || header(r, "if-none-match")?.is_some() {
        return Err(INVALID);
    }
    if q.contains_key("timeout") && q["timeout"].parse::<i64>().map_or(true, |v| v < 1) {
        return Err(QUERY);
    }
    for k in q.keys() {
        match k.as_str() {
            "timeout" | "$format" => (),
            "$select" | "$top" | "NextTableName" if method == "GET" && collection => (),
            "$filter" if method == "GET" && collection => return Err(UNSUPPORTED),
            _ => return Err(Error(400, "UnsupportedQueryParameter")),
        }
    }
    if method == "POST" {
        let ty = header(r, "content-type")?.ok_or(HEADER)?;
        if !ty
            .split(';')
            .next()
            .unwrap_or_default()
            .trim()
            .eq_ignore_ascii_case("application/json")
            || tenka_sim_wire::local::form_media_type(ty.as_bytes()).is_none()
        {
            return Err(HEADER);
        }
    }
    let fmt = Format::parse(r, &q)?;

    if method == "POST" {
        if !r.body().trim_ascii_start().starts_with(b"{") {
            return Err(INVALID);
        }
        let data: Create = serde_json::from_slice(r.body()).map_err(|_| INVALID)?;
        let name = data.name.as_str();
        check_name(name)?;
        if tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM azure_tables WHERE name=?)",
            [name],
            |r| r.get::<_, bool>(0),
        )? {
            return Err(Error(409, "TableAlreadyExists"));
        }
        if tx.query_row("SELECT count(*)>=100 FROM azure_tables", [], |r| {
            r.get::<_, bool>(0)
        })? {
            return Err(QUOTA);
        }
        one(tx.execute("INSERT INTO azure_tables(name) VALUES(?)", [name])?)?;

        return fmt.single(name, true);
    }
    if collection {
        return tables(tx, &fmt, &q);
    }
    let table = tail
        .strip_prefix("('")
        .and_then(|s| s.strip_suffix("')"))
        .ok_or(INVALID)?;
    check_name(table)?;

    let actual: String = tx
        .query_row("SELECT name FROM azure_tables WHERE name=?", [table], |r| {
            r.get(0)
        })
        .optional()?
        .ok_or(Error(404, "TableNotFound"))?;
    fmt.single(&actual, false)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn metadata_pages_keep_stored_spelling() {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute(
            "CREATE TABLE azure_tables (name TEXT NOT NULL COLLATE NOCASE UNIQUE)",
            [],
        )
        .unwrap();
        let tx = db.transaction().unwrap();
        for name in ["Zoo", "alpha"] {
            let request = Request::post("/Tables")
                .header("host", "localhost")
                .header("content-type", "application/json")
                .body(serde_json::to_vec(&json!({"TableName":name})).unwrap())
                .unwrap();
            assert_eq!(
                serve(&tx, &request, "Tables", Query::new())
                    .unwrap()
                    .status(),
                201
            );
        }
        let get = Request::get("/Tables")
            .header("host", "localhost")
            .body(vec![])
            .unwrap();
        let first = serve(&tx, &get, "Tables", query("$top=1").unwrap()).unwrap();
        let doc = |r: &Reply| serde_json::from_slice::<Value>(r.body()).unwrap();
        assert_eq!(doc(&first)["value"], json!([{"TableName":"alpha"}]));
        for selection in ["*", "", "TableName", "%20*%20", "%20", "%20TableName%20"] {
            let q = query(&format!("$top=1&$select={selection}")).unwrap();
            let page = serve(&tx, &get, "Tables", q).unwrap();
            assert_eq!(doc(&page), doc(&first), "selection {selection:?}");
            assert_eq!(page.headers(), first.headers());
        }
        let cursor = first.headers()["x-ms-continuation-nexttablename"]
            .to_str()
            .unwrap();
        let rest = serve(
            &tx,
            &get,
            "Tables",
            query(&format!("NextTableName={cursor}")).unwrap(),
        )
        .unwrap();
        assert_eq!(doc(&rest)["value"], json!([{"TableName":"Zoo"}]));
        assert!(
            !rest
                .headers()
                .contains_key("x-ms-continuation-nexttablename")
        );
    }
}
