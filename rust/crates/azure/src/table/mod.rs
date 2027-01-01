//! Azure Table Storage for the configured local owner.
mod batch;
mod entity;
mod filter;
use crate::storage::*;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use entity::{Entity, object, valid_name};
use http::{Request, Response};
use regex::Regex;
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::{collections::BTreeMap, sync::LazyLock};
use tenka_sim_core::Host;
use tenka_sim_rules::azure::{ACCOUNT, table::*};
const OPS: &[&str] = &[
    "Table_Query",
    "Table_Create",
    "Table_Delete",
    "Table_QueryEntities",
    "Table_InsertEntity",
    "Table_QueryEntityWithPartitionAndRowKey",
    "Table_UpdateEntity",
    "Table_MergeEntity",
    "Table_DeleteEntity",
    "EntityGroupTransaction",
];
const VERSION: Error = because(
    400,
    "InvalidHeaderValue",
    "The header x-ms-version must be 2019-02-02.",
);
const SERVICE: Service = Service {
    version: "2019-02-02",
    wrong_version: VERSION,
    scope: "azure_table_scope",
    limit: 4 << 20,
};
const BOUNDS: &[&str] = &[
    "API version 2019-02-02 with JSON only. Shared keys, shared access signatures, Microsoft Entra tokens and roles are not checked: only the configured local owner may call the account.",
    "The host configures the one storage account. It is not a resource of Azure Resource Manager.",
    "100 tables, 10,000 entities and 64 MiB of entities in the account; 1 MiB, 252 custom properties and 64 KiB for one text or binary value in an entity.",
    "A page has at most 1,000 items and 4 MiB of JSON. A filter has at most 15 comparisons, 32 levels and 32 KiB. A request has at most 4 MiB.",
    "A comparison is true only for a property of the same type as its constant: write 5L for an Edm.Int64 and 5.0 for an Edm.Double.",
    "Table access policies, service properties, service statistics, Atom feeds, X-HTTP-Method and the features of Azure Cosmos DB for Table are refused.",
];
pub fn capabilities() -> Value {
    json!({
        "endpoint": format!("/_simulator/providers/azure-table/{ACCOUNT}"),
        "account": ACCOUNT, "apiVersion": SERVICE.version, "operations": OPS, "bounds": BOUNDS
    })
}
pub fn handle(db: &mut Connection, host: &dyn Host, actor: &str, r: &Input) -> Reply {
    let result = admit(db, actor, r, &SERVICE, |tx, path, q| {
        if path == "$batch" && r.method() == "POST" {
            batch::run(tx, host, r, q)
        } else {
            Ok((serve(tx, host, r, path, q, None)?, true))
        }
    });
    answer(host, result)
}
/// The answer to a caller who is not the owner.
pub fn refused(host: &dyn Host) -> Reply {
    answer(host, Err(refuse(403, "AuthorizationFailure")))
}
fn answer(host: &dyn Host, result: Result<Reply>) -> Reply {
    let mut out = result.unwrap_or_else(|e| refusal(e, ""));
    out.headers_mut().insert(
        "x-ms-version",
        http::HeaderValue::from_static(SERVICE.version),
    );
    if let Ok(id) = request_id(host) {
        out.headers_mut().insert("x-ms-request-id", id);
    }
    out
}
fn request_id(host: &dyn Host) -> Result<http::HeaderValue> {
    let id = uuid(host)?;
    http::HeaderValue::from_str(&id).map_err(|_| INTERNAL)
}
/// `place` is the number of the operation in a batch, with a colon.
fn refusal(Error { status, code, text }: Error, place: &str) -> Reply {
    let text = if text.is_empty() { usual(code) } else { text };
    Response::builder()
        .status(status)
        .header(
            "content-type",
            "application/json;odata=minimalmetadata;streaming=true;charset=utf-8",
        )
        .header("x-ms-error-code", code)
        .body(
            json!({"odata.error":{"code":code,"message":{"lang":"en-US","value":format!("{place}{text}")}}})
                .to_string()
                .into_bytes(),
        )
        .unwrap()
}
const INVALID: Error = refuse(400, "InvalidInput");
const URI: Error = refuse(400, "InvalidUri");
const fn input(text: &'static str) -> Error {
    because(400, "InvalidInput", text)
}
const COLUMNS: &str =
    "SELECT partition_key,row_key,tick,properties,size FROM azure_table_entities WHERE table_id=? ";
fn encoded(value: &impl serde::Serialize) -> Result<String> {
    Ok(serde_json::to_string(value)
        .map_err(|_| INTERNAL)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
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
        return Err(because(
            400,
            "OutOfRangeInput",
            "The specified resource name length is not within the permissible limits.",
        ));
    }
    if !table_name(s) {
        return Err(refuse(400, "InvalidResourceName"));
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
        const OTHER: Error = because(
            400,
            "InvalidHeaderValue",
            "The response is JSON with odata=nometadata, minimalmetadata or fullmetadata. Accept or $format asks for something else.",
        );
        let accept = match q.get("$format").filter(|v| !v.is_empty()) {
            Some(format) => format.clone(),
            None => req
                .headers()
                .get_all("accept")
                .iter()
                .map(|v| v.to_str().map_err(|_| OTHER))
                .collect::<Result<Vec<_>>>()?
                .join(","),
        };
        let level = if accept.is_empty() {
            "minimalmetadata"
        } else {
            accept.split(',').find_map(level).ok_or(OTHER)?
        };
        let authority = header(req, "host")?
            .ok_or(HEADER)?
            .parse::<http::uri::Authority>()
            .map_err(|_| HEADER)?;
        if authority.as_str().contains('@') {
            return Err(HEADER);
        }
        Ok(Self {
            base: format!(
                "{}://{authority}/_simulator/providers/azure-table/{ACCOUNT}",
                tenka_sim_wire::scheme(req)
            ),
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
    fn describe(&self, table: &str, e: Option<&Entity>, fields: &[&str]) -> Result<Value> {
        let mut doc = if let Some(row) = e {
            row.describe(fields, self.metadata())?
        } else {
            json!({"TableName":table})
        };
        if self.level == "fullmetadata" {
            let link = link(table, e);
            doc["odata.type"] = json!(format!(
                "{ACCOUNT}.{}",
                if e.is_some() { table } else { "Tables" }
            ));
            doc["odata.id"] = json!(format!("{}/{link}", self.base));
            doc["odata.editLink"] = json!(link);
            if let Some(row) = e {
                doc["odata.etag"] = json!(row.tag()?);
                if doc.get("Timestamp").is_some() {
                    doc["Timestamp@odata.type"] = json!("Edm.DateTime");
                }
            }
        }
        Ok(doc)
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
            .body(encoded(&doc)?.into_bytes())
            .map_err(|_| INTERNAL)
    }
    fn single(
        &self,
        name: &str,
        e: Option<&Entity>,
        fields: &[&str],
        create: bool,
    ) -> Result<Reply> {
        let about = if e.is_some() { name } else { "Tables" };
        let mut out = if create && self.prefer == "return-no-content" {
            empty(204)
        } else {
            self.answer(
                self.describe(name, e, fields)?,
                &format!("{about}/@Element"),
            )?
        };
        if create {
            let url = format!("{}/{}", self.base, link(name, e));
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
        if let Some(e) = e {
            set(&mut out, "etag", &e.tag()?)?;
        }
        Ok(out)
    }
}
/// The level of metadata that one item of Accept asks for.
fn level(item: &str) -> Option<&'static str> {
    tenka_sim_wire::local::form_media_type(item.trim().as_bytes())?;
    let mut parts = item.split(';').map(str::trim);
    if !matches!(
        parts.next()?.to_ascii_lowercase().as_str(),
        "application/json" | "*/*" | "application/*"
    ) {
        return None;
    }
    let asked = parts
        .filter_map(|p| p.split_once('='))
        .find(|(k, _)| k.trim().eq_ignore_ascii_case("odata"))
        .map_or(String::new(), |(_, v)| {
            v.trim().trim_matches('"').to_ascii_lowercase()
        });
    match asked.as_str() {
        "" | "minimalmetadata" => Some("minimalmetadata"),
        "nometadata" => Some("nometadata"),
        "fullmetadata" => Some("fullmetadata"),
        _ => None,
    }
}
fn link(name: &str, e: Option<&Entity>) -> String {
    // The characters that a path segment holds as they are.
    const SEGMENT: &percent_encoding::AsciiSet = &percent_encoding::NON_ALPHANUMERIC
        .remove(b'-')
        .remove(b'_')
        .remove(b'.')
        .remove(b'~')
        .remove(b'$')
        .remove(b'&')
        .remove(b'+')
        .remove(b'=')
        .remove(b':')
        .remove(b'@');
    let quote = |s: &str| {
        percent_encoding::utf8_percent_encode(&s.replace('\'', "''"), SEGMENT).to_string()
    };
    if let Some(e) = e {
        format!(
            "{name}(PartitionKey='{}',RowKey='{}')",
            quote(&e.partition),
            quote(&e.row)
        )
    } else {
        format!("Tables('{name}')")
    }
}
fn find(tx: &Transaction<'_>, name: &str) -> Result<(i64, String)> {
    tx.query_row(
        "SELECT id,name FROM azure_tables WHERE name=?",
        [name],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )
    .optional()?
    .ok_or(refuse(404, "TableNotFound"))
}
fn top(q: &Query) -> Result<usize> {
    let n = q
        .get("$top")
        .map_or(Ok(1000), |s| s.parse::<i64>().map_err(|_| QUERY))?;
    if !(1..=1000).contains(&n) {
        return Err(refuse(400, "OutOfRangeQueryParameterValue"));
    }
    Ok(n as usize)
}
fn selected(q: &Query) -> Result<Vec<&str>> {
    let Some(s) = q
        .get("$select")
        .map(|s| s.trim())
        .filter(|s| !matches!(*s, "" | "*"))
    else {
        return Ok(vec![]);
    };
    let names = s.split(',').map(str::trim).collect::<Vec<_>>();
    if names.len() > 255 {
        return Err(input("$select names too many properties."));
    }
    for k in &names {
        valid_name(k)?;
    }
    Ok(names)
}
// Unsupported expressions must not silently return an unfiltered page.
fn tables(tx: &Transaction<'_>, fmt: &Format, q: &Query) -> Result<Reply> {
    let limit = top(q)?;
    let criteria = filter::parse(q)?;
    let fields = selected(q)?;
    if !fields.is_empty() && fields != ["TableName"] {
        return Err(input("A table has only the property TableName."));
    }
    let mut stmt = tx.prepare("SELECT name FROM azure_tables WHERE name>=? ORDER BY name")?;
    let mut page = vec![];
    let mut more = None;
    for row in stmt.query_map([token(q, "NextTableName")?], |r| r.get::<_, String>(0))? {
        let name = row?;
        if !criteria.matches(&name, None)? {
            continue;
        }
        if page.len() == limit {
            more = Some(name);
            break;
        }
        page.push(fmt.describe(&name, None, &[])?);
    }
    let mut out = fmt.answer(json!({"value":page}), "Tables")?;
    if let Some(key) = more {
        next(&mut out, "x-ms-continuation-nexttablename", &key)?;
    }
    Ok(out)
}
fn entities(tx: &Transaction<'_>, fmt: &Format, q: &Query, table: &str) -> Result<Reply> {
    let limit = top(q)?;
    let criteria = filter::parse(q)?;
    let fields = selected(q)?;
    let from = (token(q, "NextPartitionKey")?, token(q, "NextRowKey")?);
    let (id, name) = find(tx, table)?;
    let name = name.as_str();
    let mut stmt = tx.prepare(&format!(
        "{COLUMNS} AND (partition_key,row_key)>=(?,?) ORDER BY partition_key,row_key"
    ))?;
    let mut rows = stmt.query(params![id, from.0, from.1])?;
    let mut docs = vec![];
    let mut more = None;
    let mut stored = 0usize;
    let mut bytes = if fmt.metadata() {
        encoded(&json!({"odata.metadata":format!("{}/$metadata#{name}",fmt.base),"value":[]}))?
            .len()
            - 2
    } else {
        10
    };
    while let Some(r) = rows.next()? {
        let e = Entity::read(r)?;
        if !criteria.matches(name, Some(&e))? {
            continue;
        }
        stored = stored
            .checked_add(r.get::<_, u32>(4)? as usize)
            .ok_or(INTERNAL)?;
        let doc = fmt.describe(name, Some(&e), &fields)?;
        let len = encoded(&doc)?.len();
        if docs.len() == limit || (!docs.is_empty() && (stored > 4 << 20 || bytes + len > 4 << 20))
        {
            more = Some((e.partition, e.row));
            break;
        }
        bytes += len + usize::from(!docs.is_empty());
        docs.push(doc);
    }
    let mut out = fmt.answer(json!({"value":docs}), name)?;
    if let Some((pk, rk)) = more {
        next(&mut out, "x-ms-continuation-nextpartitionkey", &pk)?;
        next(&mut out, "x-ms-continuation-nextrowkey", &rk)?;
    }
    Ok(out)
}
/// The address below the account, read in the order of the checks of the service.
enum Target {
    Tables,
    Table(String),
    Entities(String),
    Entity(String, String, String),
}
fn target(r: &Input, path: &str, q: &Query) -> Result<Target> {
    static RESOURCE: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"(?s)^([^()']*)(\(.*\))?$").unwrap());
    static NAME: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"^\('([^']*)'\)$").unwrap());
    static PAIR: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"(?s)^\(PartitionKey='((?:[^']|'')*)', ?RowKey='((?:[^']|'')*)'\)$").unwrap()
    });
    if path.contains('/') {
        return Err(URI);
    }
    let path = decode(path).map_err(|_| URI)?;
    let parts = RESOURCE.captures(&path).ok_or(URI)?;
    let (name, tail) = (&parts[1], parts.get(2).map_or("", |m| m.as_str()));
    if name.is_empty()
        || q.contains_key("comp")
        || q.contains_key("restype")
        || r.headers().contains_key("x-http-method")
    {
        // The account itself, access policies, service properties, tunneled verbs.
        return Err(UNSUPPORTED);
    }
    let all = matches!(tail, "" | "()");
    if name.eq_ignore_ascii_case("tables") {
        if all {
            return Ok(Target::Tables);
        }
        let name = NAME.captures(tail).ok_or(URI)?[1].to_owned();
        check_name(&name)?;
        return Ok(Target::Table(name));
    }
    let keys = if all {
        None
    } else {
        let pair = PAIR.captures(tail).ok_or(input("The number of keys specified in the URI does not match number of key properties for the resource."))?;
        let (pk, rk) = (pair[1].replace("''", "'"), pair[2].replace("''", "'"));
        entity::check_keys(&pk, &rk)?;
        Some((pk, rk))
    };
    check_name(name)?;
    Ok(match keys {
        None => Target::Entities(name.to_owned()),
        Some((pk, rk)) => Target::Entity(name.to_owned(), pk, rk),
    })
}
fn check_query(q: &Query, allowed: &[&str]) -> Result<()> {
    if q.keys()
        .any(|k| !allowed.contains(&k.as_str()) && !matches!(k.as_str(), "timeout" | "$format"))
    {
        return Err(because(
            400,
            "UnsupportedQueryParameter",
            "The operation does not support a query parameter of the request.",
        ));
    }
    // The time limit of a request has no effect: every operation here is short.
    if q.get("timeout")
        .is_some_and(|v| v.parse::<i64>().map_or(true, |v| v < 1))
    {
        return Err(QUERY);
    }
    Ok(())
}
fn check_condition(r: &Input, allowed: bool) -> Result<Option<&str>> {
    let given = r.headers().get_all("if-match").iter().count();
    if r.headers().contains_key("if-none-match") || given > 0 && !allowed {
        return Err(input(
            "The operation does not support this condition header.",
        ));
    }
    const TAG: Error = input(
        "The etag value specified in one of the request headers is not valid. Please make sure only one etag value is specified and is valid.",
    );
    let tag = header(r, "if-match").map_err(|_| TAG)?;
    let known = |v: &str| {
        v == "*"
            || v.strip_prefix("W/\"")
                .and_then(|s| s.strip_suffix('"'))
                .is_some_and(|s| !s.contains('"'))
    };
    if tag.is_some_and(|v| !known(v)) {
        return Err(TAG);
    }
    Ok(tag)
}
fn check_media(r: &Input) -> Result<()> {
    let known = header(r, "content-type").ok().flatten().is_some_and(|ty| {
        tenka_sim_wire::local::form_media_type(ty.as_bytes()).is_some()
            && ty
                .split(';')
                .next()
                .is_some_and(|m| m.trim().eq_ignore_ascii_case("application/json"))
    });
    if known {
        Ok(())
    } else {
        Err(because(
            400,
            "InvalidHeaderValue",
            "The Content-Type of the body must be application/json.",
        ))
    }
}
fn serve(
    tx: &Transaction<'_>,
    host: &dyn Host,
    r: &Input,
    path: &str,
    q: Query,
    changes: Option<&mut batch::Changes>,
) -> Result<Reply> {
    let target = target(r, path, &q)?;
    let method = match r.method().as_str() {
        "MERGE" => "PATCH",
        other => other,
    };
    let allowed: &[&str] = match (&target, method) {
        (Target::Tables, "GET") => &["$filter", "$select", "$top", "NextTableName"],
        (Target::Entities(_), "GET") => &[
            "$filter",
            "$select",
            "$top",
            "NextPartitionKey",
            "NextRowKey",
        ],
        (Target::Entity(..), "GET") => &["$select"],
        (Target::Tables | Target::Entities(_), "POST")
        | (Target::Table(_), "GET" | "DELETE")
        | (Target::Entity(..), "PUT" | "PATCH" | "DELETE") => &[],
        _ => return Err(refuse(405, "MethodNotAllowed")),
    };
    check_query(&q, allowed)?;
    let condition = check_condition(r, matches!(target, Target::Entity(..)) && method != "GET")?;
    if !matches!(method, "GET" | "DELETE") {
        check_media(r)?;
    }
    if changes.is_some() && (method == "GET" || matches!(target, Target::Tables | Target::Table(_)))
    {
        return Err(input("A change set holds only changes of entities."));
    }
    match target {
        Target::Tables if method == "GET" => tables(tx, &Format::parse(r, &q)?, &q),
        Target::Tables => create_table(tx, r, &q),
        Target::Table(name) => {
            if method == "GET" {
                let fmt = Format::parse(r, &q)?;
                return fmt.single(&find(tx, &name)?.1, None, &[], false);
            }
            let (id, _) = find(tx, &name)?;
            one(tx.execute("DELETE FROM azure_tables WHERE id=?", [id])?)?;
            if tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM azure_table_entities WHERE table_id=?)",
                [id],
                |r| r.get::<_, bool>(0),
            )? {
                return Err(INTERNAL);
            }
            Ok(empty(204))
        }
        Target::Entities(name) if method == "GET" => {
            entities(tx, &Format::parse(r, &q)?, &q, &name)
        }
        Target::Entities(name) => {
            let mut e = Entity::parse(r.body(), None)?;
            if let Some(set) = changes {
                set.add(&name, &e.partition, &e.row)?;
            }
            let (id, actual) = find(tx, &name)?;
            if load(tx, id, &e.partition, &e.row)?.is_some() {
                return Err(refuse(409, "EntityAlreadyExists"));
            }
            e.save(tx, host, id)?;
            Format::parse(r, &q)?.single(&actual, Some(&e), &[], true)
        }
        Target::Entity(name, pk, rk) if method == "GET" => {
            let fields = selected(&q)?;
            let fmt = Format::parse(r, &q)?;
            let (id, actual) = find(tx, &name)?;
            let e = load(tx, id, &pk, &rk)?.ok_or(MISSING)?;
            fmt.single(&actual, Some(&e), &fields, false)
        }
        Target::Entity(name, pk, rk) => {
            let sent = if method == "DELETE" {
                None
            } else {
                Some(Entity::parse(r.body(), Some((&pk, &rk)))?)
            };
            if let Some(set) = changes {
                set.add(&name, &pk, &rk)?;
            }
            if sent.is_none() && condition.is_none() {
                return Err(because(
                    400,
                    "MissingRequiredHeader",
                    "The header If-Match is required to delete an entity.",
                ));
            }
            let (id, _) = find(tx, &name)?;
            let old = load(tx, id, &pk, &rk)?;
            if let Some(expected) = condition {
                let current = old.as_ref().ok_or(MISSING)?;
                if expected != "*" && expected != current.tag()? {
                    return Err(refuse(412, "UpdateConditionNotSatisfied"));
                }
            }
            let Some(mut e) = sent else {
                one(tx.execute(
                    "DELETE FROM azure_table_entities WHERE table_id=? AND partition_key=? AND row_key=?",
                    params![id, pk, rk],
                )?)?;
                return Ok(empty(204));
            };
            if method == "PATCH"
                && let Some(mut prior) = old
            {
                prior.props.append(&mut e.props);
                e.props = prior.props;
            }
            e.save(tx, host, id)?;
            let mut out = empty(204);
            set(&mut out, "etag", &e.tag()?)?;
            Ok(out)
        }
    }
}
fn load(tx: &Transaction<'_>, id: i64, pk: &str, rk: &str) -> Result<Option<Entity>> {
    Ok(tx
        .query_row(
            &format!("{COLUMNS} AND partition_key=? AND row_key=?"),
            params![id, pk, rk],
            Entity::read,
        )
        .optional()?)
}
fn create_table(tx: &Transaction<'_>, r: &Input, q: &Query) -> Result<Reply> {
    const BODY: Error = input("The body must be a JSON object with TableName only.");
    let mut data = object(r.body()).map_err(|_| BODY)?;
    let name = data.remove("TableName").unwrap_or_else(|| json!(""));
    let name = name.as_str().ok_or(BODY)?;
    if data.keys().any(|s| s != "odata.type") || data.values().any(|v| !v.is_string()) {
        return Err(BODY);
    }
    check_name(name)?;
    if name.eq_ignore_ascii_case("tables") {
        return Err(because(
            400,
            "InvalidResourceName",
            "The table name is reserved.",
        ));
    }
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM azure_tables WHERE name=?)",
        [name],
        |r| r.get::<_, bool>(0),
    )? {
        return Err(refuse(409, "TableAlreadyExists"));
    }
    if tx.query_row("SELECT count(*)>=100 FROM azure_tables", [], |r| {
        r.get::<_, bool>(0)
    })? {
        return Err(QUOTA);
    }
    one(tx.execute("INSERT INTO azure_tables(name) VALUES(?)", [name])?)?;
    Format::parse(r, q)?.single(name, None, &[], true)
}

/// The texts of the official lists of errors, except for QuotaExceeded, which
/// is a limit of the simulator.
fn usual(code: &str) -> &'static str {
    match code {
        "AuthorizationFailure" => "Only the configured local Azure owner may use this account.",
        "DuplicatePropertiesSpecified" => "A property is specified more than one time.",
        "EntityAlreadyExists" => "The specified entity already exists.",
        "EntityTooLarge" => "The entity is larger than the maximum size permitted.",
        "InternalError" => "The server encountered an internal error. Please retry the request.",
        "InvalidDuplicateRow" => {
            "A command with this RowKey is already present in the batch. An entity can appear only once in a batch."
        }
        "InvalidInput" => "One of the request inputs is not valid.",
        "InvalidQueryParameterValue" => {
            "An invalid value was specified for one of the query parameters in the request URI."
        }
        "InvalidResourceName" => "The specified resource name contains invalid characters.",
        "InvalidUri" => "The requested URI doesn't represent any resource on the server.",
        "InvalidValueType" => "The value specified is invalid.",
        "MethodNotAllowed" => "The requested method is not allowed on the specified resource.",
        "NoAuthenticationInformation" => "The request has no valid access token of the simulator.",
        "NotImplemented" => "The requested operation is not implemented on the specified resource.",
        "OutOfRangeInput" => "One of the request inputs is out of range.",
        "OutOfRangeQueryParameterValue" => {
            "A query parameter specified in the request URI is outside the permissible range."
        }
        "PropertiesNeedValue" => "The values are not specified for all properties in the entity.",
        "PropertyNameInvalid" => "The property name is invalid.",
        "PropertyNameTooLong" => "The property name exceeds the maximum allowed length.",
        "PropertyValueTooLarge" => "The property value is larger than the maximum size permitted.",
        "QuotaExceeded" => "The account is at a limit of the simulator.",
        "RequestBodyTooLarge" => "The size of the request body exceeds the maximum size permitted.",
        "ResourceNotFound" => "The specified resource does not exist.",
        "TableAlreadyExists" => "The table specified already exists.",
        "TableNotFound" => "The table specified does not exist.",
        "TooManyProperties" => "The entity contains more properties than allowed.",
        "UpdateConditionNotSatisfied" => {
            "The update condition specified in the request was not satisfied."
        }
        _ => "The value of a header is not valid.",
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::storage::testing::fixture;

    #[test]
    fn stale_and_invalid_merges_preserve_the_entity_and_tag() {
        let mut send = fixture(SERVICE.version, "application/json", handle);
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
        let mut send = fixture(SERVICE.version, "application/json", handle);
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
                && mime.contains("1:The specified entity already exists.")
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
