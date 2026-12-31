//! The digest is over Go's typed JSON, including null for an omitted slice.
//! Input is the bounded byte buffer read by the CLI, never a request path.
use super::{Error, Result, create_project, description_ok, name, one};
use rusqlite::{Connection, OptionalExtension, TransactionBehavior, params};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha2::{Digest, Sha256};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Fixture {
    spaces: Vec<Space>,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Space {
    name: String,
    region_name: String,
    display_name: String,
    #[serde(default)]
    description: String,
    projects: Option<Vec<Project>>,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Project {
    display_name: String,
    #[serde(default)]
    description: String,
    workflows: Option<Vec<Source>>,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Source {
    id: String,
    name: String,
    source_repository_name: String,
    source_branch_name: String,
    definition: Definition,
    run_mode: String,
    status: String,
}
#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Definition {
    path: String,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
struct Workflow {
    #[serde(flatten)]
    source: Source,
    created_time: String,
    last_updated_time: String,
}
pub(super) fn workflow(raw: &str) -> Result<Value> {
    let record: Workflow = serde_json::from_str(raw).map_err(|_| Error::Internal)?;
    for stamp in [&record.created_time, &record.last_updated_time] {
        OffsetDateTime::parse(stamp, &Rfc3339).map_err(|_| Error::Internal)?;
    }
    serde_json::to_value(record).map_err(|_| Error::Internal)
}
pub(super) fn uuid(text: &str) -> bool {
    text.len() == 36
        && text.bytes().enumerate().all(|(i, c)| {
            if matches!(i, 8 | 13 | 18 | 23) {
                c == b'-'
            } else {
                c.is_ascii_hexdigit()
            }
        })
}
fn text(s: &str, max: usize) -> bool {
    !s.is_empty() && s.len() <= max && s.trim() == s && !s.chars().any(char::is_control)
}
impl Source {
    fn valid(&self) -> bool {
        let repo = &self.source_repository_name;
        let path = &self.definition.path;
        uuid(&self.id)
            && text(&self.name, 100)
            && text(&self.source_branch_name, 100)
            && (1..=100).contains(&repo.len())
            && repo
                .bytes()
                .all(|c| c.is_ascii_alphanumeric() || b"._-".contains(&c))
            && !matches!(repo.as_str(), "." | "..")
            && !repo.ends_with(".git")
            && text(path, 256)
            && path.starts_with(".codecatalyst/workflows/")
            && !path.contains('\\')
            && path.split('/').all(|s| !matches!(s, "" | "." | ".."))
            && (path.ends_with(".yml") || path.ends_with(".yaml"))
            && matches!(self.run_mode.as_str(), "QUEUED" | "PARALLEL" | "SUPERSEDED")
            && matches!(self.status.as_str(), "ACTIVE" | "INVALID")
    }
}
// Serde structs also accept positional arrays. The Go fixture requires objects,
// and rejects explicit null even when missing fields would receive defaults.
fn object_tree(v: &Value) -> bool {
    match v {
        Value::Object(fields) => fields.iter().all(|(key, value)| match key.as_str() {
            "spaces" | "projects" | "workflows" => value
                .as_array()
                .is_some_and(|rows| rows.iter().all(object_tree)),
            "definition" => object_tree(value),
            _ => value.is_string(),
        }),
        _ => false,
    }
}
fn encoded<T: Serialize>(v: &T) -> Result<String> {
    Ok(serde_json::to_string(v)
        .map_err(|_| Error::Internal)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
}

pub fn import(
    db: &mut Connection,
    data: &[u8],
    millis: i64,
    mut fresh: impl FnMut() -> Result<String>,
) -> Result<()> {
    if data.len() > 1 << 20
        || !object_tree(&serde_json::from_slice(data).map_err(|_| Error::Invalid)?)
    {
        return Err(Error::Invalid);
    }
    let input: Fixture = serde_json::from_slice(data).map_err(|_| Error::Invalid)?;
    let digest = Sha256::digest(encoded(&input)?.as_bytes());
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let receipt: Option<Vec<u8>> = tx
        .query_row(
            "SELECT digest FROM aws_cc_import WHERE singleton=1",
            [],
            |r| r.get(0),
        )
        .optional()?;
    if let Some(saved) = receipt {
        if saved != digest.as_slice() {
            return Err(Error::Conflict);
        }
        tx.commit()?;
        return Ok(());
    }
    if !(1..=100).contains(&input.spaces.len()) {
        return Err(Error::Invalid);
    }
    let now = OffsetDateTime::from_unix_timestamp_nanos(i128::from(millis) * 1_000_000)
        .map_err(|_| Error::Internal)?
        .format(&Rfc3339)
        .map_err(|_| Error::Internal)?;
    for s in input.spaces {
        let projects = s.projects.unwrap_or_default();
        if !name(&s.name, false)
            || !name(&s.display_name, true)
            || !description_ok(&s.description)
            || !matches!(s.region_name.as_str(), "us-west-2" | "eu-west-1")
            || projects.len() > 100
        {
            return Err(Error::Invalid);
        }
        one(tx.execute(
            "INSERT INTO aws_cc_spaces(name,region,display,description,cursor) VALUES(?,?,?,?,?)",
            params![
                s.name,
                s.region_name,
                s.display_name,
                s.description,
                fresh()?
            ],
        )?)?;
        for p in projects {
            let workflows = p.workflows.unwrap_or_default();
            if !name(&p.display_name, true)
                || !description_ok(&p.description)
                || workflows.len() > 100
            {
                return Err(Error::Invalid);
            }
            let project = create_project(&tx, &s.name, &p.display_name, &p.description, &fresh()?)?;
            for mut source in workflows {
                if !source.valid() {
                    return Err(Error::Invalid);
                }
                source.id.make_ascii_lowercase();
                let record = Workflow {
                    source,
                    created_time: now.clone(),
                    last_updated_time: now.clone(),
                };
                one(tx.execute(
                    "INSERT INTO aws_cc_workflows(space,project,id,data,cursor) VALUES(?,?,?,?,?)",
                    params![
                        s.name,
                        project,
                        record.source.id,
                        encoded(&record)?,
                        fresh()?
                    ],
                )?)?;
            }
        }
    }
    one(tx.execute(
        "INSERT INTO aws_cc_import(singleton,digest) VALUES(1,?)",
        [digest.as_slice()],
    )?)?;
    tx.commit()?;
    Ok(())
}
