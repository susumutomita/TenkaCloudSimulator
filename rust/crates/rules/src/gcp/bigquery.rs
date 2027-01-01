//! BigQuery metadata decisions for one configured project. The adapter supplies
//! a transaction snapshot, allocated sequence numbers and host milliseconds.
use alloc::{
    collections::{BTreeMap, BTreeSet},
    format,
    string::String,
    vec::Vec,
};
use serde::{Deserialize, Serialize};

#[derive(Debug, PartialEq, Eq)]
pub struct Error {
    pub status: u16,
    pub reason: &'static str,
    pub message: String,
}
impl Error {
    pub fn new(status: u16, reason: &'static str, message: impl Into<String>) -> Self {
        Self {
            status,
            reason,
            message: message.into(),
        }
    }
    pub fn invalid(message: impl Into<String>) -> Self {
        Self::new(400, "invalid", message)
    }
}
type Result<T> = core::result::Result<T, Error>;
pub fn clip(value: &str) -> String {
    match value.char_indices().nth(64) {
        Some((at, _)) => format!("{}...", &value[..at]),
        None => value.into(),
    }
}

#[derive(Clone, Debug, Deserialize, Serialize)]
pub struct Field {
    pub name: String,
    #[serde(rename = "type")]
    pub kind: String,
    pub mode: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Metadata {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub friendly_name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub labels: BTreeMap<String, String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub fields: Vec<Field>,
}

#[derive(Default)]
pub struct Changes {
    // Absent stays unchanged. Empty text clears the saved value.
    pub friendly_name: Option<String>,
    pub description: Option<String>,
    pub clear_labels: bool,
    pub labels: BTreeMap<String, Option<String>>,
    pub fields: Option<Vec<Field>>,
    pub location: Option<String>,
}

const RESERVED: [&str; 9] = [
    "_TABLE_",
    "_FILE_",
    "_PARTITION",
    "_ROW_TIMESTAMP",
    "__ROOT__",
    "_COLIDENTIFIER",
    "_CHANGE_SEQUENCE_NUMBER",
    "_CHANGE_TYPE",
    "_CHANGE_TIMESTAMP",
];
fn schema(mut fields: Vec<Field>, current: &[Field], table: &str) -> Result<Vec<Field>> {
    if !(1..=100).contains(&fields.len()) {
        return Err(Error::invalid(
            "schema.fields must hold 1 to 100 columns in the simulator.",
        ));
    }
    let mut seen = BTreeSet::new();
    for f in &mut fields {
        let name = f.name.to_ascii_uppercase();
        if name.is_empty()
            || name.len() > 300
            || name.as_bytes()[0].is_ascii_digit()
            || !name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
            || RESERVED.iter().any(|p| name.starts_with(p))
        {
            return Err(Error::invalid(format!(
                "Invalid field name {}: it must begin with a letter or an underscore, have at most 300 letters, digits and underscores and not begin with a reserved prefix.",
                clip(&f.name)
            )));
        }
        if !seen.insert(name) {
            return Err(Error::invalid(format!(
                "Field {} already exists in schema",
                clip(&f.name)
            )));
        }
        f.kind=match f.kind.to_ascii_uppercase().as_str(){
 "INT64"|"INTEGER"=>"INTEGER","FLOAT64"|"FLOAT"=>"FLOAT","BOOL"|"BOOLEAN"=>"BOOLEAN","STRING"=>"STRING","DATE"=>"DATE","TIMESTAMP"=>"TIMESTAMP",
 _=>return Err(Error::invalid(format!("Type {} of field {} is not supported by the simulator: use STRING, INTEGER, FLOAT, BOOLEAN, DATE or TIMESTAMP.",clip(&f.kind),clip(&f.name))))
 }.into();
        f.mode = f.mode.to_uppercase();
        if !matches!(f.mode.as_str(), "NULLABLE" | "REQUIRED") {
            return Err(Error::invalid(format!(
                "Mode {} of field {} is not supported by the simulator: use NULLABLE or REQUIRED.",
                clip(&f.mode),
                clip(&f.name)
            )));
        }
        if f.description.chars().count() > 1024 {
            return Err(Error::invalid(
                "The description of a field has at most 1,024 characters.",
            ));
        }
    }
    if current.is_empty() {
        return Ok(fields);
    }
    // Preserve existing ordinal positions and spelling, even for reordered patches.
    let refuse = |why: String| {
        Error::invalid(format!(
            "Provided Schema does not match Table {table}. {why}"
        ))
    };
    let mut ordered = Vec::with_capacity(fields.len());
    for old in current {
        let index = fields
            .iter()
            .position(|f| f.name.eq_ignore_ascii_case(&old.name))
            .ok_or_else(|| refuse(format!("Field {} is missing in new schema", old.name)))?;
        let mut f = fields.remove(index);
        if f.kind != old.kind {
            return Err(refuse(format!(
                "Field {} has changed type from {} to {}",
                old.name, old.kind, f.kind
            )));
        }
        if old.mode == "NULLABLE" && f.mode != "NULLABLE" {
            return Err(refuse(format!(
                "Field {} has changed mode from NULLABLE to REQUIRED",
                old.name
            )));
        }
        f.name.clone_from(&old.name);
        ordered.push(f);
    }
    for f in fields {
        if f.mode != "NULLABLE" {
            return Err(refuse(format!(
                "Cannot add required fields to an existing schema. (field: {})",
                f.name
            )));
        }
        ordered.push(f);
    }
    Ok(ordered)
}

#[derive(Debug, Clone)]
pub struct Record {
    pub seq: i64,
    pub id: String,
    pub location: String,
    pub created: i64,
    pub modified: i64,
    pub revision: i64,
    pub body: Metadata,
    pub rows: i64,
    pub stored: i64,
    pub logical: i64,
}

/// Records are scoped by the adapter to this project (datasets) or to
/// the loaded parent sequence (tables). Missing parents must fail first.
pub struct Collection<'a> {
    pub project: &'a str,
    pub dataset: Option<&'a Record>,
    pub records: &'a [Record],
}

impl Collection<'_> {
    pub fn name(&self, id: &str) -> String {
        match self.dataset {
            Some(d) => format!("{}:{}.{id}", self.project, d.id),
            None => format!("{}:{id}", self.project),
        }
    }
    fn subject(&self, id: &str) -> String {
        format!(
            "{} {}",
            if self.dataset.is_some() {
                "Table"
            } else {
                "Dataset"
            },
            self.name(id)
        )
    }
    pub fn get(&self, id: &str) -> Result<&Record> {
        self.records
            .iter()
            .find(|r| r.id == id)
            .ok_or_else(|| Error::new(404, "notFound", format!("Not found: {}", self.subject(id))))
    }
    pub fn insert(
        &self,
        id: String,
        changes: Changes,
        regions: &[String],
        seq: i64,
        now: i64,
        syntax: &impl Syntax,
    ) -> Result<Record> {
        let location = if let Some(owner) = self.dataset {
            if id.len() > 1024 || !syntax.table(&id) {
                return Err(Error::invalid(format!("Invalid table ID {}.", clip(&id))));
            }
            if changes.fields.is_none() {
                return Err(Error::new(
                    400,
                    "required",
                    "Required parameter is missing: the simulator stores no table without a schema",
                ));
            }
            owner.location.clone()
        } else {
            if id.is_empty()
                || id.len() > 1024
                || !id.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
            {
                return Err(Error::invalid(format!(
                    "Invalid dataset ID {}. Dataset IDs must be alphanumeric (plus underscores) and must be at most 1024 characters long.",
                    clip(&id)
                )));
            }
            let place = changes.location.as_deref().unwrap_or("US");
            ["US", "EU"]
                .into_iter()
                .chain(regions.iter().map(String::as_str))
                .find(|r| r.eq_ignore_ascii_case(place))
                .ok_or_else(|| {
                    Error::invalid(format!("Location {} is not simulated.", clip(place)))
                })?
                .into()
        };
        let body = self.change(&id, Metadata::default(), changes, syntax)?;
        if self.records.iter().any(|r| r.id == id) {
            return Err(Error::new(
                409,
                "duplicate",
                format!("Already Exists: {}", self.subject(&id)),
            ));
        }
        if self.records.len() >= 100 {
            let what = if self.dataset.is_some() {
                "tables of a dataset"
            } else {
                "datasets"
            };
            return Err(Error::new(
                403,
                "quotaExceeded",
                format!("Quota exceeded: the simulator stores at most 100 {what}."),
            ));
        }
        Ok(Record {
            seq,
            id,
            location,
            created: now,
            modified: now,
            revision: 1,
            body,
            rows: 0,
            stored: 0,
            logical: 0,
        })
    }
    fn change(
        &self,
        id: &str,
        mut body: Metadata,
        changes: Changes,
        syntax: &impl Syntax,
    ) -> Result<Metadata> {
        for (target, value) in [
            (&mut body.friendly_name, changes.friendly_name),
            (&mut body.description, changes.description),
        ] {
            if let Some(text) = value {
                if text.chars().count() > 16384 {
                    return Err(Error::invalid(
                        "friendlyName and description have at most 16,384 characters.",
                    ));
                }
                *target = (!text.is_empty()).then_some(text);
            }
        }
        if changes.clear_labels {
            body.labels.clear()
        }
        for (key, value) in changes.labels {
            if let Some(value) = value {
                if !syntax.label(&key, &value) {
                    return Err(Error::invalid(format!(
                        "Invalid label {}: keys and values have at most 63 lowercase letters, digits, underscores and dashes, and a key begins with a letter.",
                        clip(&key)
                    )));
                }
                body.labels.insert(key, value);
            } else {
                body.labels.remove(&key);
            }
        }
        if body.labels.len() > 64 {
            return Err(Error::invalid("A resource has at most 64 labels."));
        }
        if let Some(fields) = changes.fields {
            if self.dataset.is_none() {
                return Err(Error::invalid(
                    "dataset.schema is not supported by the simulator.",
                ));
            }
            body.fields = schema(fields, &body.fields, &self.name(id))?;
        }
        Ok(body)
    }
    pub fn patch(
        &self,
        id: &str,
        changes: Changes,
        given: Condition,
        now: i64,
        syntax: &impl Syntax,
    ) -> Result<Record> {
        let mut r = self.matched(id, given)?.clone();
        if self.dataset.is_none()
            && changes
                .location
                .as_ref()
                .is_some_and(|l| !l.eq_ignore_ascii_case(&r.location))
        {
            return Err(Error::invalid("Cannot change the location of a dataset."));
        }
        r.body = self.change(id, r.body, changes, syntax)?;
        r.modified = r.modified.max(now);
        r.revision += 1;
        Ok(r)
    }
    fn matched(&self, id: &str, given: Condition) -> Result<&Record> {
        let r = self.get(id)?;
        if given != Condition::Any && given != Condition::Tag(r.seq, r.revision) {
            return Err(Error::new(412, "conditionNotMet", "Precondition Failed"));
        }
        Ok(r)
    }
    /// Return the sequence to remove in the same transaction. Dataset
    /// deletion cascades through the existing foreign key.
    pub fn delete(
        &self,
        id: &str,
        given: Condition,
        has_tables: bool,
        delete_contents: bool,
    ) -> Result<i64> {
        let r = self.matched(id, given)?;
        if self.dataset.is_none() && has_tables && !delete_contents {
            return Err(Error::new(
                400,
                "resourceInUse",
                format!("{} is still in use", self.subject(id)),
            ));
        }
        Ok(r.seq)
    }
    pub fn list(
        &self,
        all: bool,
        after: &str,
        size: Option<usize>,
    ) -> (Vec<&Record>, Option<&str>) {
        let limit = size.unwrap_or(50).min(1000);
        let mut page: Vec<_> = self
            .records
            .iter()
            .filter(|r| {
                r.id.as_str() > after && (self.dataset.is_some() || all || !r.id.starts_with('_'))
            })
            .collect();
        page.sort_unstable_by_key(|r| &r.id);
        let more = page.len() > limit;
        page.truncate(limit);
        let next = page.last().filter(|_| more).map(|r| r.id.as_str());
        (page, next)
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Condition {
    Any,
    Tag(i64, i64),
    Invalid,
}

/// Unicode categories are supplied by the provider's lexical adapter.
pub trait Syntax {
    fn table(&self, id: &str) -> bool;
    fn label(&self, key: &str, value: &str) -> bool;
}
