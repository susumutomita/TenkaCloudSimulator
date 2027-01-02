//! Parent sequences for metadata and row requests are always resolved in the
//! configured project and in the same transaction as the change.
use super::{
    Collection, Error, Names, Record, Result, Syntax, condition,
    datasets::{self, Selection, internal, refusal},
    describe, parse,
};
use crate::{OWNER, PROJECT, front::first, rest, text};
use http::{Request, Response};
use rusqlite::{Connection, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::{
    catalog::LOCATIONS,
    rest::{Method, Project},
};

struct Path<'a> {
    project: &'a str,
    parent: Option<&'a str>,
    id: Option<&'a str>,
    action: Option<&'a str>,
}

fn route(path: &str) -> Option<Path<'_>> {
    let (project, resource) = path.strip_prefix(datasets::PREFIX)?.split_once('/')?;
    let mut parts = resource.split('/');
    if parts.next()? != "datasets" {
        return None;
    }
    let name = parts.next();
    let (parent, id) = match parts.next() {
        None => (None, name),
        Some("tables") => (name, parts.next()),
        _ => return None,
    };
    let action = parts.next();
    if action.is_some()
        && (id.is_none() || parent.is_none() || !matches!(action, Some("insertAll" | "data")))
    {
        return None;
    }
    parts.next().is_none().then_some(Path {
        action,
        project,
        parent,
        id,
    })
}

pub fn owns(path: &str) -> bool {
    route(path).is_some()
}

#[derive(PartialEq, Eq)]
enum Target {
    Datasets,
    Dataset,
    Tables,
    Table,
    InsertAll,
    Data,
}

impl Path<'_> {
    fn target(&self) -> Target {
        match self.action {
            Some("insertAll") => return Target::InsertAll,
            Some("data") => return Target::Data,
            _ => {}
        }
        match (self.parent, self.id) {
            (None, None) => Target::Datasets,
            (None, Some(_)) => Target::Dataset,
            (Some(_), None) => Target::Tables,
            (Some(_), Some(_)) => Target::Table,
        }
    }
}

struct MethodSpec {
    verb: &'static str,
    target: Target,
    name: &'static str,
    method: Method<'static>,
}

const BODY: usize = 64 << 10;
const fn spec(
    verb: &'static str,
    target: Target,
    name: &'static str,
    permission: &'static str,
    query: &'static [&'static str],
    body_limit: usize,
) -> MethodSpec {
    MethodSpec {
        verb,
        target,
        name,
        method: Method {
            permission,
            query,
            body_limit,
        },
    }
}
const METHODS: &[MethodSpec] = &[
    spec(
        "POST",
        Target::Datasets,
        "datasets.insert",
        "bigquery.datasets.create",
        &[],
        BODY,
    ),
    spec(
        "GET",
        Target::Dataset,
        "datasets.get",
        "bigquery.datasets.get",
        &[],
        0,
    ),
    spec(
        "GET",
        Target::Datasets,
        "datasets.list",
        "bigquery.datasets.get",
        &["all", "maxResults", "pageToken"],
        0,
    ),
    spec(
        "PATCH",
        Target::Dataset,
        "datasets.patch",
        "bigquery.datasets.update",
        &[],
        BODY,
    ),
    spec(
        "DELETE",
        Target::Dataset,
        "datasets.delete",
        "bigquery.datasets.delete",
        &["deleteContents"],
        0,
    ),
    spec(
        "POST",
        Target::Tables,
        "tables.insert",
        "bigquery.tables.create",
        &[],
        BODY,
    ),
    spec(
        "GET",
        Target::Table,
        "tables.get",
        "bigquery.tables.get",
        &[],
        0,
    ),
    spec(
        "GET",
        Target::Tables,
        "tables.list",
        "bigquery.tables.list",
        &["maxResults", "pageToken"],
        0,
    ),
    spec(
        "PATCH",
        Target::Table,
        "tables.patch",
        "bigquery.tables.update",
        &[],
        BODY,
    ),
    spec(
        "DELETE",
        Target::Table,
        "tables.delete",
        "bigquery.tables.delete",
        &[],
        0,
    ),
    spec(
        "POST",
        Target::InsertAll,
        "tabledata.insertAll",
        "bigquery.tables.updateData",
        &[],
        1 << 20,
    ),
    spec(
        "GET",
        Target::Data,
        "tabledata.list",
        "bigquery.tables.getData",
        &[
            "startIndex",
            "formatOptions.useInt64Timestamp",
            "maxResults",
            "pageToken",
        ],
        0,
    ),
];

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console":false, "project":PROJECT, "endpoint":"/_simulator/providers/gcp/bigquery/v2",
        "methods":METHODS.iter().map(|m|m.name).collect::<Vec<_>>()
    })))
}

fn unsupported() -> Error {
    Error::new(
        501,
        "notImplemented",
        "The simulator does not serve this BigQuery method.",
    )
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let Some(path) = route(request.uri().path()).filter(|p| !p.project.is_empty()) else {
        return refusal(unsupported());
    };
    let Some(spec) = METHODS
        .iter()
        .find(|m| m.verb == request.method().as_str() && m.target == path.target())
    else {
        return refusal(unsupported());
    };
    let context = Project {
        service: "BigQuery",
        project: PROJECT.get(),
        owner: OWNER.get(),
        locations: &[],
    };
    if let Err(denied) =
        context.authorize(Some(subject), path.project, "", Some(&spec.method), None)
    {
        let name = text::clip(path.project);
        let permission = spec.method.permission;
        let message = format!(
            "Access Denied: Project {name}: User does not have {permission} permission in project {name}."
        );
        let mut response = refusal(Error::new(denied.code, "accessDenied", message));
        response.headers_mut().insert(
            "x-simulator-gcp-permission",
            http::HeaderValue::from_static(permission),
        );
        return response;
    }
    match serve(db, host, context.project, path, spec, request) {
        Ok(Some(value)) => rest::reply(200, &value),
        Ok(None) => Response::builder()
            .status(204)
            .body(Vec::new())
            .expect("fixed status"),
        Err(e) => refusal(e),
    }
}

fn decode(raw: &str) -> Result<String> {
    rest::decode(raw, false)
        .filter(|s| s.len() <= 1024 && Names.table(s))
        .ok_or_else(|| Error::invalid("Invalid ID in the path."))
}

fn serve(
    db: &mut Connection,
    host: &dyn Host,
    project: &str,
    path: Path<'_>,
    spec: &MethodSpec,
    request: &Request<Vec<u8>>,
) -> Result<Option<Value>> {
    let parent = path.parent.map(decode).transpose()?;
    let id = path.id.map(decode).transpose()?;
    if parent.is_none() && spec.verb == "GET" {
        return datasets::stored(db, project, id.as_deref(), request).map(Some);
    }
    let params = datasets::validate(
        request.uri().query().unwrap_or_default(),
        spec.method.query,
        request.body(),
        spec.method.body_limit,
    )?;
    let input = if spec.method.body_limit > 0 {
        if !rest::is_json(request.headers()) {
            return Err(Error::invalid("The request body must be application/json."));
        }
        let what = if spec.target == Target::InsertAll {
            "request"
        } else if parent.is_some() {
            "table"
        } else {
            "dataset"
        };
        let malformed = || {
            Error::invalid(format!(
                "{what} must be one JSON object without repeated members."
            ))
        };
        text::object(request.body()).ok_or_else(malformed)?;
        serde_json::from_slice(request.body()).map_err(|_| malformed())?
    } else {
        Value::Null
    };
    let contents = match first(&params, "deleteContents")
        .to_ascii_lowercase()
        .as_str()
    {
        "" | "false" => false,
        "true" => true,
        _ => {
            return Err(Error::invalid(
                "Invalid value for deleteContents: it must be true or false.",
            ));
        }
    };
    let given = condition(
        request
            .headers()
            .get(http::header::IF_MATCH)
            .map_or("", |h| h.to_str().unwrap_or("invalid")),
    );
    let tx = db.transaction().map_err(internal)?;
    // Inserts need the collection for the existing duplicate and quota rules.
    // A parent or individual dataset needs only one record.
    let selection = match parent.as_deref().or(id.as_deref()) {
        Some(id) => Selection::Get(id),
        None => Selection::List {
            all: true,
            after: String::new(),
            size: 100,
        },
    };
    let records = datasets::load(&tx, project, &selection)?;
    let datasets = Collection {
        project,
        dataset: None,
        records: &records,
    };
    let tables;
    let collection = if let Some(dataset) = parent.as_deref() {
        let owner = datasets.get(dataset)?;
        tables = load_tables(&tx, owner, id.as_deref())?;
        Collection {
            project,
            dataset: Some(owner),
            records: &tables,
        }
    } else {
        datasets
    };
    let mut reply = match (spec.verb, id.as_deref()) {
        ("POST", Some(id)) if spec.target == Target::InsertAll => {
            super::rows::insert(&tx, &collection, id, &input, host.unix_millis())?
        }
        ("GET", Some(id)) if spec.target == Target::Data => {
            super::rows::list(&tx, collection.get(id)?, &params)?
        }
        ("GET", Some(id)) => describe(&collection, collection.get(id)?, true),
        ("GET", None) => {
            let token = first(&params, "pageToken");
            let size = datasets::page_size(first(&params, "maxResults"));
            super::list_with_size(&collection, true, token, size)?
        }
        ("POST", None) => {
            let (name, changes) = parse(&collection, None, &input)?;
            let regions = LOCATIONS[1..]
                .iter()
                .map(|s| s.to_string())
                .collect::<Vec<_>>();
            let mut record =
                collection.insert(name, changes, &regions, 0, host.unix_millis(), &Names)?;
            record.seq = insert(&tx, &collection, &record)?;
            describe(&collection, &record, true)
        }
        ("PATCH", Some(id)) => {
            let (_, changes) = parse(&collection, Some(id), &input)?;
            let record = collection.patch(id, changes, given, host.unix_millis(), &Names)?;
            save(&tx, &collection, &record)?;
            describe(&collection, &record, true)
        }
        ("DELETE", Some(id)) => {
            remove(&tx, &collection, id, given, contents)?;
            tx.commit().map_err(internal)?;
            return Ok(None);
        }
        _ => return Err(unsupported()),
    };
    datasets::project_fields(&mut reply, first(&params, "fields"));
    tx.commit().map_err(internal)?;
    Ok(Some(reply))
}

fn load_tables(tx: &Transaction<'_>, owner: &Record, id: Option<&str>) -> Result<Vec<Record>> {
    let mut statement = tx
        .prepare(
            "SELECT seq,id,body,revision,created,modified,row_count,stored_bytes,logical_bytes
        FROM gcp_bigquery_tables WHERE dataset=?1 AND (?2 IS NULL OR id=?2) ORDER BY id LIMIT 101",
        )
        .map_err(internal)?;
    let mut rows = statement.query(params![owner.seq, id]).map_err(internal)?;
    let mut records = Vec::new();
    while let Some(row) = rows.next().map_err(internal)? {
        let body: String = row.get(2).map_err(internal)?;
        records.push(Record {
            seq: row.get(0).map_err(internal)?,
            id: row.get(1).map_err(internal)?,
            location: owner.location.clone(),
            body: serde_json::from_str(&body).map_err(internal)?,
            revision: row.get(3).map_err(internal)?,
            created: row.get(4).map_err(internal)?,
            modified: row.get(5).map_err(internal)?,
            rows: row.get(6).map_err(internal)?,
            stored: row.get(7).map_err(internal)?,
            logical: row.get(8).map_err(internal)?,
        });
    }
    Ok(records)
}

fn insert(tx: &Transaction<'_>, collection: &Collection<'_>, r: &Record) -> Result<i64> {
    let body = rest::go_json(&r.body).map_err(internal)?;
    if let Some(owner) = collection.dataset {
        tx.query_row(
            "INSERT INTO gcp_bigquery_tables(dataset,id,body,created,modified)
             VALUES(?,?,?,?,?) RETURNING seq",
            params![owner.seq, r.id, body, r.created, r.modified],
            |row| row.get(0),
        )
    } else {
        tx.query_row(
            "INSERT INTO gcp_bigquery_datasets(project,id,location,body,created,modified)
             VALUES(?,?,?,?,?,?) RETURNING seq",
            params![
                collection.project,
                r.id,
                r.location,
                body,
                r.created,
                r.modified
            ],
            |row| row.get(0),
        )
    }
    .map_err(internal)
}

fn save(tx: &Transaction<'_>, collection: &Collection<'_>, record: &Record) -> Result<()> {
    let body = rest::go_json(&record.body).map_err(internal)?;
    if let Some(owner) = collection.dataset {
        tx.execute(
            "UPDATE gcp_bigquery_tables SET body=?,revision=?,modified=?
             WHERE dataset=? AND seq=?",
            params![
                body,
                record.revision,
                record.modified,
                owner.seq,
                record.seq
            ],
        )
    } else {
        tx.execute(
            "UPDATE gcp_bigquery_datasets SET body=?,revision=?,modified=?
             WHERE project=? AND seq=?",
            params![
                body,
                record.revision,
                record.modified,
                collection.project,
                record.seq
            ],
        )
    }
    .map_err(internal)?;

    Ok(())
}

fn remove(
    tx: &Transaction<'_>,
    collection: &Collection<'_>,
    id: &str,
    given: super::Condition,
    contents: bool,
) -> Result<()> {
    let r = collection.get(id)?;
    let (used, populated) = if collection.dataset.is_some() {
        (false, r.rows != 0)
    } else {
        tx.query_row(
            "SELECT count(*),coalesce(max(row_count<>0),0)
             FROM gcp_bigquery_tables WHERE dataset=?",
            [r.seq],
            |row| Ok((row.get::<_, i64>(0)? > 0, row.get::<_, bool>(1)?)),
        )
        .map_err(internal)?
    };
    let seq = collection.delete(id, given, used, contents)?;
    // Never cascade into row data on a database shared with the Go CLI.
    if populated {
        return Err(unsupported());
    }
    if let Some(owner) = collection.dataset {
        tx.execute(
            "DELETE FROM gcp_bigquery_tables WHERE dataset=? AND seq=?",
            params![owner.seq, seq],
        )
    } else {
        tx.execute(
            "DELETE FROM gcp_bigquery_datasets WHERE project=? AND seq=?",
            params![collection.project, seq],
        )
    }
    .map_err(internal)?;

    Ok(())
}
