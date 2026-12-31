use super::*;
mod entity;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use entity::{Entity, object, valid_name};
use regex::Regex;
use std::sync::LazyLock;
pub(super) const OPS: &[&str] = &[
    "Table_Query",
    "Table_Create",
    "Table_Query_One",
    "Table_Delete",
    "Table_QueryEntities",
    "Table_InsertEntity",
    "Table_QueryEntityWithPartitionAndRowKey",
    "Table_UpdateEntity",
    "Table_MergeEntity",
    "Table_DeleteEntity",
];
const INVALID: Error = Error(400, "InvalidInput");
const METHOD: Error = Error(405, "MethodNotAllowed");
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
            prefer: header(req, "prefer")?.unwrap_or("").to_ascii_lowercase(),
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
fn link(name: &str, e: Option<&Entity>) -> String {
    let quote = |s: &str| {
        percent_encoding::utf8_percent_encode(
            &s.replace('\'', "''"),
            percent_encoding::NON_ALPHANUMERIC,
        )
        .to_string()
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
    .ok_or(Error(404, "TableNotFound"))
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
        return Err(INVALID);
    }
    for k in &names {
        valid_name(k)?;
    }
    Ok(names)
}
// Unsupported expressions must not silently return an unfiltered page.
fn filter(q: &Query, allowed: &[&str]) -> Result<Option<(String, String)>> {
    static EQ: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^([A-Za-z]+) +eq +'((?:[^']|'')*)'$").unwrap());
    let Some(f) = q.get("$filter").map(|s| s.trim()).filter(|s| !s.is_empty()) else {
        return Ok(None);
    };
    if f.len() > 32768 {
        return Err(INVALID);
    }
    let cap = EQ.captures(f).ok_or(INVALID)?;
    if !allowed.contains(&&cap[1]) {
        return Err(INVALID);
    }
    Ok(Some((cap[1].to_owned(), cap[2].replace("''", "'"))))
}
fn tables(tx: &Transaction<'_>, fmt: &Format, q: &Query) -> Result<Reply> {
    let limit = top(q)?;
    let fields = selected(q)?;
    if !fields.is_empty() && fields != ["TableName"] {
        return Err(INVALID);
    }
    let criteria = filter(q, &["TableName"])?;
    let mut stmt = tx.prepare("SELECT name FROM azure_tables WHERE name>=? ORDER BY name")?;
    let mut page = vec![];
    let mut more = None;
    for row in stmt.query_map([token(q, "NextTableName")?], |r| r.get::<_, String>(0))? {
        let name = row?;
        if criteria.as_ref().is_some_and(|(_, v)| *v != name) {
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
fn entities(tx: &Transaction<'_>, fmt: &Format, q: &Query, id: i64, name: &str) -> Result<Reply> {
    let limit = top(q)?;
    let fields = selected(q)?;
    let criteria = filter(q, &["PartitionKey", "RowKey"])?;
    let mut stmt = tx.prepare(&format!(
        "{COLUMNS} AND (partition_key,row_key)>=(?,?) ORDER BY partition_key,row_key"
    ))?;
    let mut rows = stmt.query(params![
        id,
        token(q, "NextPartitionKey")?,
        token(q, "NextRowKey")?
    ])?;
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
        if criteria.as_ref().is_some_and(|(k, v)| {
            v != if k == "PartitionKey" {
                &e.partition
            } else {
                &e.row
            }
        }) {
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
pub(super) fn serve(
    tx: &Transaction<'_>,
    host: &dyn Host,
    r: &Input,
    path: &str,
    q: Query,
) -> Result<Reply> {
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
    let condition = header(r, "if-match")?;
    if header(r, "if-none-match")?.is_some()
        || condition.is_some_and(|v| {
            tables_route
                || collection
                || !matches!(method, "DELETE" | "PATCH" | "MERGE" | "PUT")
                || (v != "*"
                    && !v
                        .strip_prefix("W/\"")
                        .and_then(|s| s.strip_suffix('"'))
                        .is_some_and(|s| !s.contains('"')))
        })
    {
        return Err(INVALID);
    }
    if q.contains_key("timeout") && q["timeout"].parse::<i64>().map_or(true, |v| v < 1) {
        return Err(QUERY);
    }
    for k in q.keys() {
        if matches!(k.as_str(), "timeout" | "$format") {
            continue;
        }
        if method != "GET"
            || !match k.as_str() {
                "$select" => !tables_route || collection,
                "$top" | "$filter" => collection,
                "NextTableName" => collection && tables_route,
                "NextPartitionKey" | "NextRowKey" => collection && !tables_route,
                _ => false,
            }
        {
            return Err(Error(400, "UnsupportedQueryParameter"));
        }
    }
    if !matches!(method, "GET" | "DELETE") {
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
    if tables_route {
        return match (collection, method) {
            (true, "GET") => tables(tx, &fmt, &q),
            (true, "POST") => {
                let mut data = object(r.body())?;
                let name = data.remove("TableName").ok_or(INVALID)?;
                let name = name.as_str().ok_or(INVALID)?;
                if data.keys().any(|s| s != "odata.type") || data.values().any(|v| !v.is_string()) {
                    return Err(INVALID);
                }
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
                fmt.single(name, None, &[], true)
            }
            (false, "GET" | "DELETE") => {
                let table = tail
                    .strip_prefix("('")
                    .and_then(|s| s.strip_suffix("')"))
                    .ok_or(INVALID)?;
                check_name(table)?;
                let (id, actual) = find(tx, table)?;
                if method == "GET" {
                    return fmt.single(&actual, None, &[], false);
                }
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
            _ => Err(METHOD),
        };
    }
    check_name(name)?;
    let (id, actual) = find(tx, name)?;
    if collection && method == "GET" {
        return entities(tx, &fmt, &q, id, &actual);
    }
    let keys = if collection {
        if method != "POST" {
            return Err(METHOD);
        }
        None
    } else {
        static PAIR: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(r"^\(PartitionKey='((?:[^']|'')*)', ?RowKey='((?:[^']|'')*)'\)$").unwrap()
        });
        let cap = PAIR.captures(tail).ok_or(INVALID)?;
        let (pk, rk) = (cap[1].replace("''", "'"), cap[2].replace("''", "'"));
        if !key(&pk) || !key(&rk) {
            return Err(Error(400, "OutOfRangeInput"));
        }
        Some((pk, rk))
    };
    let load = |pk: &str, rk: &str| {
        tx.query_row(
            &format!("{COLUMNS} AND partition_key=? AND row_key=?"),
            params![id, pk, rk],
            Entity::read,
        )
        .optional()
    };
    if let Some((pk, rk)) = &keys {
        if !matches!(method, "GET" | "DELETE" | "PUT" | "PATCH" | "MERGE") {
            return Err(METHOD);
        }
        if method == "DELETE" && condition.is_none() {
            return Err(Error(400, "MissingRequiredHeader"));
        }
        let old = load(pk, rk)?;
        if method == "GET" {
            return fmt.single(&actual, Some(&old.ok_or(MISSING)?), &selected(&q)?, false);
        }
        if let Some(expected) = condition {
            let current = old.as_ref().ok_or(MISSING)?;
            if expected != "*" && expected != current.tag()? {
                return Err(Error(412, "UpdateConditionNotSatisfied"));
            }
        }
        if method == "DELETE" {
            one(tx.execute("DELETE FROM azure_table_entities WHERE table_id=? AND partition_key=? AND row_key=?",params![id,pk,rk])?)?;
            return Ok(empty(204));
        }
        let mut e = Entity::parse(r.body(), Some((pk, rk)))?;
        if method != "PUT"
            && let Some(mut prior) = old
        {
            prior.props.append(&mut e.props);
            e.props = prior.props;
        }
        e.save(tx, host, id)?;
        let mut out = empty(204);
        set(&mut out, "etag", &e.tag()?)?;
        Ok(out)
    } else {
        let mut e = Entity::parse(r.body(), None)?;
        if load(&e.partition, &e.row)?.is_some() {
            return Err(Error(409, "EntityAlreadyExists"));
        }
        e.save(tx, host, id)?;
        fmt.single(&actual, Some(&e), &[], true)
    }
}
