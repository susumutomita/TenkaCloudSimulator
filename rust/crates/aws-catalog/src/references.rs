//! Declared catalog dependencies. All lookups use the caller's connection,
//! including the reverse scan inside a deleting transaction.
use crate::{
    Service,
    raw::{Fault, Raw},
    region,
    store::{self, Row, read},
    value::Failure,
};
use rusqlite::Connection;
use serde_json::Value;
use std::collections::BTreeMap;

#[cfg(test)]
mod tests;

#[derive(Debug)]
pub enum Error {
    Store(store::Error),
    Modeled(Failure),
}
pub type Result<T> = std::result::Result<T, Error>;
impl From<store::Error> for Error {
    fn from(e: store::Error) -> Self {
        Self::Store(e)
    }
}
impl From<rusqlite::Error> for Error {
    fn from(e: rusqlite::Error) -> Self {
        Self::Store(e.into())
    }
}
impl From<Failure> for Error {
    fn from(e: Failure) -> Self {
        Self::Modeled(e)
    }
}

type Document = BTreeMap<String, Raw>;

/// Follow dotted object members and flatten one list level for each [].
/// A null object member is absent. A null list element remains an item.
pub fn ref_items<'a>(document: &'a Document, path: &str) -> Vec<&'a Raw> {
    let mut current: Vec<&Raw> = Vec::new();
    for (i, segment) in path.split('.').enumerate() {
        let name = segment.trim_end_matches(['[', ']']);
        let depth = (segment.len() - name.len()) / 2;
        let mut next = if i == 0 {
            document.get(name).into_iter().collect::<Vec<_>>()
        } else {
            current
                .into_iter()
                .filter_map(|v| match v {
                    Raw::Object(object) => object.get(name),
                    _ => None,
                })
                .collect()
        };
        next.retain(|v| !matches!(v, Raw::Null));
        for _ in 0..depth {
            next = next
                .into_iter()
                .flat_map(|v| match v {
                    Raw::Array(items) => items.as_slice(),
                    _ => &[],
                })
                .collect();
        }
        current = next;
    }
    current
}

pub fn ref_values<'a>(document: &'a Document, path: &str) -> Vec<&'a str> {
    ref_items(document, path)
        .into_iter()
        .filter_map(|v| match v {
            Raw::String(s) => Some(s.as_str()),
            _ => None,
        })
        .collect()
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Reference<'a> {
    pub path: &'a str,
    pub kind: &'a str,
    pub by_id: bool,
}
impl Reference<'_> {
    pub fn names(self, target: &Row) -> &str {
        if self.by_id { &target.id } else { &target.arn }
    }
}

pub fn references(resource: &Value) -> Vec<Reference<'_>> {
    let mut out = Vec::new();
    for (key, by_id) in [("Refs", false), ("RefIDs", true)] {
        if let Some(map) = resource.get(key).and_then(Value::as_object) {
            for (path, kind) in map {
                if let Some(kind) = kind.as_str() {
                    out.push(Reference { path, kind, by_id });
                }
            }
        }
    }
    out.sort_by_key(|r| r.path);
    out
}

fn field<'a>(spec: &'a Value, key: &str) -> &'a str {
    spec.get(key).and_then(Value::as_str).unwrap_or_default()
}

fn modeled(kind: &str, code: &str, message: String) -> Error {
    Error::Modeled(Failure {
        fields: Default::default(),
        fault: Fault {
            kind: kind.into(),
            message,
        },
        code: (!code.is_empty()).then(|| code.to_owned()),
    })
}

/// Run the request-wide SAR and PCS guards in `before`, then the resource's
/// CheckRef callback for each resolved row, including duplicate references.
pub fn check_refs_in(
    db: &Connection,
    service: &Service,
    region: &str,
    resource: &Value,
    document: &Document,
    before: impl FnOnce() -> Result<()>,
    mut check: impl FnMut(&Row) -> Result<()>,
) -> Result<()> {
    before()?;
    let spec = service.definition();
    for reference in references(resource) {
        let kind = reference.kind;
        for value in ref_values(document, reference.path) {
            let found = if reference.by_id {
                read::find_by(
                    db,
                    &spec.model,
                    &region::scope(service, kind, region),
                    kind,
                    "",
                    value,
                    "id",
                )
            } else {
                read::find_arn(db, &spec.model, value)
            };
            match found {
                Ok(row) if row.kind == kind => check(&row)?,
                Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
                    let target = spec
                        .resources
                        .iter()
                        .find(|r| field(r, "Kind") == kind)
                        .ok_or(store::Error::Invalid("unknown catalog reference kind"))?;
                    return Err(modeled(
                        "notfound",
                        field(target, "Missing"),
                        format!("The referenced {kind} {value} does not exist."),
                    ));
                }
                Err(e) => return Err(e.into()),
            }
        }
    }
    Ok(())
}

/// The caller must retain the deleting transaction across this check and
/// the actual delete. References may originate in any region or parent.
pub fn referenced(
    db: &Connection,
    service: &Service,
    resource: &Value,
    target: &Row,
) -> Result<()> {
    let in_use = field(resource, "InUse");
    if in_use.is_empty() {
        return Ok(());
    }
    let kind = field(resource, "Kind");
    for other in &service.definition().resources {
        let mut refs = references(other);
        refs.retain(|r| r.kind == kind);
        if refs.is_empty() {
            continue;
        }
        let other_kind = field(other, "Kind");
        for candidate in read::list_kind(db, &target.service, other_kind)? {
            for reference in &refs {
                if ref_values(&candidate.document, reference.path)
                    .contains(&reference.names(target))
                {
                    let message = match field(resource, "InUseMessage") {
                        "" => format!(
                            "The {kind} {} is still referenced by the {other_kind} {}.",
                            target.name, candidate.name
                        ),
                        text => text.to_owned(),
                    };
                    return Err(modeled("dependents", in_use, message));
                }
            }
        }
    }
    Ok(())
}
