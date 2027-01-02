//! BigQuery metadata. The HTTP surface ends at dataset and table metadata.
mod datasets;
mod metadata;
pub use datasets::{dataset_response, read_datasets};
pub use metadata::{capabilities, handle, owns};
pub mod parse;
pub mod value;

use base64::prelude::*;
use regex::Regex;
use serde_json::{Map, Value, json};
use std::sync::LazyLock;
use tenka_sim_rules::gcp::bigquery::{
    Changes, Collection, Condition, Error, Field, Record, Syntax,
};

type Object = Map<String, Value>;
type Result<T> = std::result::Result<T, Error>;

pub struct Names;
impl Syntax for Names {
    fn table(&self, id: &str) -> bool {
        static TABLE: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(r"^[\p{L}\p{M}\p{N}\p{Pc}\p{Pd}\p{Zs}]+$").expect("BigQuery table ID")
        });
        TABLE.is_match(id)
    }
    fn label(&self, key: &str, value: &str) -> bool {
        static KEY: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(r"^[\p{Ll}\p{Lo}][\p{Ll}\p{Lo}\p{N}_-]{0,62}$").expect("BigQuery label key")
        });
        static VALUE: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(r"^[\p{Ll}\p{Lo}\p{N}_-]{0,63}$").expect("BigQuery label value")
        });
        KEY.is_match(key) && VALUE.is_match(value)
    }
}
fn tag(seq: i64, revision: i64) -> String {
    BASE64_STANDARD.encode(format!("{seq}.{revision}"))
}
pub fn condition(header: &str) -> Condition {
    if matches!(header, "" | "*") {
        return Condition::Any;
    }
    let given = header.trim_matches('"');
    if let Ok(decoded) = BASE64_STANDARD.decode(given)
        && let Ok(text) = str::from_utf8(&decoded)
        && let Some((seq, rev)) = text.split_once('.')
        && let (Ok(seq), Ok(rev)) = (seq.parse(), rev.parse())
        && tag(seq, rev) == given
    {
        return Condition::Tag(seq, rev);
    }
    Condition::Invalid
}

fn members<'a>(v: &'a Value, what: &str, known: &str, output: &str) -> Result<&'a Object> {
    let obj = v.as_object().ok_or_else(|| {
        Error::invalid(format!(
            "{what} must be one JSON object without repeated members."
        ))
    })?;
    for key in obj.keys() {
        if !known
            .split_whitespace()
            .chain(output.split_whitespace())
            .any(|k| k == key)
        {
            return Err(Error::invalid(format!(
                "{what}.{} is not supported by the simulator.",
                tenka_sim_rules::gcp::bigquery::clip(key)
            )));
        }
    }
    Ok(obj)
}
fn text<'a>(obj: &'a Object, key: &str, default: &'a str) -> Result<&'a str> {
    match obj.get(key) {
        None | Some(Value::Null) => Ok(default),
        Some(v) => v
            .as_str()
            .ok_or_else(|| Error::invalid(format!("Invalid value for {key}."))),
    }
}

fn columns(v: &Value) -> Result<Vec<Field>> {
    let schema = members(v, "schema", "fields", "")?;
    let fields = match schema.get("fields") {
        None | Some(Value::Null) => return Ok(Vec::new()),
        Some(fields) => fields
            .as_array()
            .ok_or_else(|| Error::invalid("Invalid value for fields."))?,
    };
    if fields.len() > 100 {
        return Err(Error::invalid(
            "schema.fields must hold 1 to 100 columns in the simulator.",
        ));
    }
    fields
        .iter()
        .enumerate()
        .map(|(i, f)| {
            let obj = members(
                f,
                &format!("schema.fields[{i}]"),
                "name type mode description",
                "",
            )?;
            Ok(Field {
                name: text(obj, "name", "")?.into(),
                kind: text(obj, "type", "")?.into(),
                mode: text(obj, "mode", "NULLABLE")?.into(),
                description: text(obj, "description", "")?.into(),
            })
        })
        .collect()
}

/// A path ID denotes a patch. Inserts require a resource reference.
pub fn parse(
    collection: &Collection<'_>,
    path_id: Option<&str>,
    value: &Value,
) -> Result<(String, Changes)> {
    let (what, reference, known, output, parts, id_key) = if collection.dataset.is_some() {
        (
            "table",
            "tableReference",
            "tableReference friendlyName description labels schema",
            "kind etag id selfLink creationTime lastModifiedTime type location numRows numBytes",
            "projectId datasetId tableId",
            "tableId",
        )
    } else {
        (
            "dataset",
            "datasetReference",
            "datasetReference friendlyName description labels location",
            "kind etag id selfLink creationTime lastModifiedTime type",
            "projectId datasetId",
            "datasetId",
        )
    };
    let obj = members(value, what, known, output)?;
    let mut id = "";
    if let Some(v) = obj.get(reference) {
        let inner = members(v, reference, parts, "")?;
        for (part, want) in [
            ("projectId", Some(collection.project)),
            ("datasetId", collection.dataset.map(|d| d.id.as_str())),
        ] {
            if let Some(expected) = want {
                let named = text(inner, part, "")?;
                if !named.is_empty() && named != expected {
                    return Err(Error::invalid(format!(
                        "{reference}.{part} does not match the path of the request."
                    )));
                }
            }
        }
        id = text(inner, id_key, "")?;
    } else if path_id.is_none() {
        return Err(Error::new(
            400,
            "required",
            format!("Required parameter is missing: {reference}"),
        ));
    }
    if let Some(path) = path_id {
        if !id.is_empty() && id != path {
            return Err(Error::invalid(format!(
                "{reference} does not match the path of the request."
            )));
        }
        id = path;
    }
    let mut changes = Changes::default();
    if collection.dataset.is_none() && obj.get("location").is_some_and(|v| !v.is_null()) {
        changes.location = Some(text(obj, "location", "")?.into())
    }
    for (key, target) in [
        ("friendlyName", &mut changes.friendly_name),
        ("description", &mut changes.description),
    ] {
        if obj.contains_key(key) {
            *target = Some(text(obj, key, "")?.into())
        }
    }
    match obj.get("labels") {
        None => (),
        Some(Value::Null) => changes.clear_labels = true,
        Some(v) => {
            changes.labels = serde_json::from_value(v.clone())
                .map_err(|_| Error::invalid("Invalid value for labels."))?
        }
    }
    if let Some(schema) = obj.get("schema") {
        // Like Go's patchTable, check the reference first, then the target,
        // then the schema. Only table requests admit a schema member.
        if let Some(path) = path_id {
            collection.get(path)?;
        }
        changes.fields = Some(columns(schema)?);
    }
    Ok((id.into(), changes))
}

pub fn describe(c: &Collection<'_>, r: &Record, detail: bool) -> Value {
    let mut out = if let Some(d) = c.dataset {
        json!({"kind":"bigquery#table","id":c.name(&r.id),"tableReference":{"projectId":c.project,"datasetId":d.id,"tableId":r.id},"type":"TABLE","creationTime":r.created.to_string()})
    } else {
        json!({"kind":"bigquery#dataset","id":c.name(&r.id),"datasetReference":{"projectId":c.project,"datasetId":r.id},"location":r.location})
    };
    if let Some(name) = &r.body.friendly_name {
        out["friendlyName"] = json!(name)
    }
    if !r.body.labels.is_empty() {
        out["labels"] = json!(r.body.labels)
    }
    if detail {
        if let Some(description) = &r.body.description {
            out["description"] = json!(description)
        }
        out["etag"] = json!(tag(r.seq, r.revision));
        out["lastModifiedTime"] = json!(r.modified.to_string());
        if c.dataset.is_some() {
            out["location"] = json!(r.location);
            out["schema"] = json!({"fields":r.body.fields});
            out["numRows"] = json!(r.rows.to_string());
            out["numBytes"] = json!(r.logical.to_string());
        } else {
            out["type"] = json!("DEFAULT");
            out["creationTime"] = json!(r.created.to_string());
        }
    }
    out
}

pub fn list(c: &Collection<'_>, all: bool, token: &str, size: Option<usize>) -> Result<Value> {
    list_with_size(c, all, token, Ok(size))
}

fn list_with_size(
    c: &Collection<'_>,
    all: bool,
    token: &str,
    size: Result<Option<usize>>,
) -> Result<Value> {
    let prefix = c
        .dataset
        .map_or_else(|| "datasets\n".to_owned(), |d| format!("tables/{}\n", d.id));
    let after = page_after(token, &prefix)?;
    Ok(list_page(c, all, &after, size?, &prefix))
}

fn page_after(token: &str, prefix: &str) -> Result<String> {
    if token.is_empty() {
        return Ok(String::new());
    }
    let invalid = || Error::invalid("Invalid page token for this list.");
    let decoded = BASE64_URL_SAFE_NO_PAD
        .decode(token)
        .map_err(|_| invalid())?;
    str::from_utf8(&decoded)
        .ok()
        .and_then(|s| s.strip_prefix(prefix))
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .ok_or_else(invalid)
}

fn list_page(
    c: &Collection<'_>,
    all: bool,
    after: &str,
    size: Option<usize>,
    prefix: &str,
) -> Value {
    let (key, mut out) = if c.dataset.is_some() {
        (
            "tables",
            json!({"kind":"bigquery#tableList","totalItems":c.records.len()}),
        )
    } else {
        ("datasets", json!({"kind":"bigquery#datasetList"}))
    };
    let (page, next) = c.list(all, after, size);
    if !page.is_empty() {
        out[key] = Value::Array(page.into_iter().map(|r| describe(c, r, false)).collect())
    }
    if let Some(last) = next {
        out["nextPageToken"] = json!(BASE64_URL_SAFE_NO_PAD.encode(format!("{prefix}{last}")))
    }
    out
}
