//! The stored triggers.
use super::{LOCATIONS, TO_FUNCTIONS};
use crate::front::{Result, exhausted, exists, missing};
use crate::{PROJECT, message, moment, regional::resource, rest::go_json};
use rusqlite::{OptionalExtension, ToSql, Transaction, params};
use serde_json::{Map, Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::ENVIRONMENT;
use tenka_sim_rules::gcp::eventarc::{self as rules, Filter, Watched};

/// Where a trigger sends its events. It is stored as kind/location/ID, and a
/// delivery has its own, because an event goes to where its trigger pointed
/// when it happened.
#[derive(Debug, Clone, PartialEq)]
pub struct Destination {
    /// WORKFLOWS or FUNCTIONS, which is also their collection in a name.
    pub kind: &'static str,
    pub at: String,
    pub id: String,
}

pub const WORKFLOWS: &str = "workflows";
pub const FUNCTIONS: &str = "functions";

impl Destination {
    pub fn new(kind: &'static str, at: &str, id: &str) -> Self {
        let (at, id) = (at.to_owned(), id.to_owned());
        Self { kind, at, id }
    }
    pub fn read(stored: &str) -> Result<Self> {
        let mut parts = stored.splitn(3, '/');
        let first = parts.next();
        let kind = [WORKFLOWS, FUNCTIONS]
            .into_iter()
            .find(|kind| first == Some(kind));
        match (kind, parts.next(), parts.next()) {
            (Some(kind), Some(at), Some(id)) => Ok(Self::new(kind, at, id)),
            _ => Err(format!("a trigger has the unknown destination {stored:?}").into()),
        }
    }
    fn stored(&self) -> String {
        format!("{}/{}/{}", self.kind, self.at, self.id)
    }
    fn name(&self) -> String {
        resource(&self.at, self.kind, &self.id)
    }
}

/// A row of the table. Times and labels stay as they are stored.
pub struct Trigger {
    pub seq: i64,
    pub id: String,
    pub kind: String,
    location: String,
    uid: String,
    bucket: String,
    to: Destination,
    once: bool,
    labels: Option<Map<String, Value>>,
    created: String,
    updated: String,
    code: String,
    problem: String,
    dropped: i64,
}

impl Trigger {
    pub fn name(&self) -> String {
        resource(&self.location, "triggers", &self.id)
    }
    pub fn etag(&self) -> String {
        format!("{}-{}", self.seq, self.updated)
    }
    /// The name of the function that the trigger belongs to, empty without one.
    pub fn function(&self) -> String {
        if self.to.kind == FUNCTIONS {
            self.to.name()
        } else {
            String::new()
        }
    }

    /// The google.cloud.eventarc.v1.Trigger.
    pub fn show(&self) -> Map<String, Value> {
        let mut out = Map::from_iter(
            [
                ("name", json!(self.name())),
                ("uid", json!(self.uid)),
                ("createTime", json!(self.created)),
                ("updateTime", json!(self.updated)),
                (
                    "eventFilters",
                    json!([
                        {"attribute": "type", "value": self.kind},
                        {"attribute": "bucket", "value": self.bucket},
                    ]),
                ),
                (
                    "destination",
                    if self.to.kind == FUNCTIONS {
                        json!({"cloudFunction": self.to.name()})
                    } else {
                        json!({"workflow": self.to.name()})
                    },
                ),
                ("eventDataContentType", json!("application/json")),
                ("etag", json!(self.etag())),
            ]
            .map(|(name, value)| (name.to_owned(), value)),
        );
        if let Some(labels) = self.labels.as_ref().filter(|labels| !labels.is_empty()) {
            out.insert("labels".into(), Value::Object(labels.clone()));
        }
        if self.once {
            out.insert("retryPolicy".into(), json!({"maxAttempts": 1}));
        }
        let mut conditions = Map::new();
        if !self.code.is_empty() {
            let mut condition = json!({"code": self.code});
            if !self.problem.is_empty() {
                condition["message"] = json!(self.problem);
            }
            conditions.insert("delivery".into(), condition);
        }
        if let Some(lost) = rules::lost(self.dropped) {
            let condition = json!({"code": "RESOURCE_EXHAUSTED", "message": lost});
            conditions.insert("queue".into(), condition);
        }
        if !conditions.is_empty() {
            out.insert("conditions".into(), Value::Object(conditions));
        }
        out
    }
}

fn load(tx: &Transaction<'_>, which: &str, arguments: &[&dyn ToSql]) -> Result<Vec<Trigger>> {
    let mut query = tx.prepare(&format!(
        "SELECT seq, location, id, uid, type, bucket, destination, once, labels, created, updated, code, problem, dropped
         FROM gcp_eventarc_triggers WHERE project=? AND {which}"
    ))?;
    let mut rows = query.query(arguments)?;
    let mut all = Vec::new();
    while let Some(row) = rows.next()? {
        all.push(Trigger {
            seq: row.get(0)?,
            location: row.get(1)?,
            id: row.get(2)?,
            uid: row.get(3)?,
            kind: row.get(4)?,
            bucket: row.get(5)?,
            to: Destination::read(&row.get::<_, String>(6)?)?,
            once: row.get(7)?,
            labels: serde_json::from_str(&row.get::<_, String>(8)?)?,
            created: row.get(9)?,
            updated: row.get(10)?,
            code: row.get(11)?,
            problem: row.get(12)?,
            dropped: row.get(13)?,
        });
    }
    Ok(all)
}

/// The triggers of a location, sorted by ID.
pub fn all(tx: &Transaction<'_>, location: &str) -> Result<Vec<Trigger>> {
    load(tx, "location=? ORDER BY id", &[&PROJECT, &location])
}

pub fn find(tx: &Transaction<'_>, location: &str, id: &str) -> Result<Trigger> {
    let found = load(tx, "location=? AND id=?", &[&PROJECT, &location, &id])?;
    found.into_iter().next().ok_or_else(|| {
        let name = resource(location, "triggers", id);
        missing(format!("The trigger {name} does not exist."))
    })
}

/// Refuses a bucket from which the trigger could receive nothing.
fn check_bucket(tx: &Transaction<'_>, location: &str, bucket: &str) -> Result<()> {
    let at: Option<String> = tx
        .query_row(
            "SELECT location FROM gcp_storage_buckets WHERE environment=? AND name=? AND project=?",
            [ENVIRONMENT, bucket, PROJECT.get()],
            |r| r.get(0),
        )
        .optional()?;
    Ok(rules::bucket(bucket, at.as_deref(), location)?)
}

/// The labels as they are stored, null without any.
fn stored(labels: Option<&Value>) -> Result<String> {
    Ok(go_json(&labels.unwrap_or(&Value::Null))?)
}

pub struct New<'a> {
    pub location: &'a str,
    pub id: &'a str,
    pub to: &'a Destination,
    pub watched: Watched<'a>,
    pub once: bool,
    pub labels: Option<&'a Value>,
}

/// Stores a new trigger. The caller wakes the worker of its destination.
pub fn insert(tx: &Transaction<'_>, host: &dyn Host, new: &New<'_>) -> Result<()> {
    check_bucket(tx, new.location, new.watched.bucket)?;
    let (count, taken): (i64, bool) = tx.query_row(
        "SELECT COUNT(*), TOTAL(location=? AND id=?)>0 FROM gcp_eventarc_triggers WHERE project=?",
        [new.location, new.id, PROJECT.get()],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if taken {
        let name = resource(new.location, "triggers", new.id);
        return Err(exists(format!("The trigger {name} already exists.")));
    }
    if count >= rules::MOST_TRIGGERS {
        return Err(exhausted(format!(
            "The simulator holds at most {} triggers.",
            rules::MOST_TRIGGERS
        )));
    }
    tx.execute(
        "INSERT INTO gcp_eventarc_triggers(project,location,id,uid,type,bucket,destination,once,labels,created,updated)
         VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?10)",
        params![
            PROJECT,
            new.location,
            new.id,
            message::uuid(host)?,
            new.watched.kind,
            new.watched.bucket,
            new.to.stored(),
            new.once,
            stored(new.labels)?,
            moment::stamp(host.unix_nanos()),
        ],
    )?;
    Ok(())
}

/// Changes a trigger and forgets how its earlier deliveries ended.
pub fn update(
    tx: &Transaction<'_>,
    host: &dyn Host,
    before: &Trigger,
    bucket: &str,
    to: &Destination,
    labels: Option<&Value>,
) -> Result<()> {
    check_bucket(tx, &before.location, bucket)?;
    tx.execute(
        "UPDATE gcp_eventarc_triggers SET bucket=?, destination=?, labels=?, updated=?, code='', problem='', dropped=0 WHERE seq=?",
        params![
            bucket,
            to.stored(),
            stored(labels)?,
            moment::stamp(host.unix_nanos()),
            before.seq
        ],
    )?;
    Ok(())
}

pub fn delete(tx: &Transaction<'_>, seq: i64) -> Result<()> {
    tx.execute("DELETE FROM gcp_eventarc_triggers WHERE seq=?", [seq])?;
    Ok(())
}

/// The trigger of a function.
pub struct Binding<'a> {
    pub location: &'a str,
    pub bucket: &'a str,
    /// The type of the events.
    pub kind: &'a str,
    /// The location of the function, and its ID.
    pub at: &'a str,
    pub function: &'a str,
    /// Whether a failed delivery is not repeated.
    pub once: bool,
}

/// Creates the trigger of a function in tx and returns its name.
pub fn bind(tx: &Transaction<'_>, host: &dyn Host, binding: &Binding<'_>) -> Result<String> {
    rules::region(binding.location, LOCATIONS)?;
    let mut random = [0; 8];
    host.random(&mut random)?;
    let digits = 100_000 + u64::from_le_bytes(random) % 900_000;
    let id = format!("{}-{digits}", binding.function);
    let filter = |attribute, value| Filter {
        attribute,
        value,
        operator: "",
    };
    let filters = [
        filter("type", binding.kind),
        filter("bucket", binding.bucket),
    ];
    let to = Destination::new(FUNCTIONS, binding.at, binding.function);
    let new = New {
        location: binding.location,
        id: &id,
        to: &to,
        watched: rules::watched(filters)?,
        once: binding.once,
        labels: None,
    };
    insert(tx, host, &new)?;
    TO_FUNCTIONS.bell.ring();
    Ok(resource(binding.location, "triggers", &id))
}

/// Deletes the trigger of a function in tx with the deliveries that wait.
pub fn unbind(tx: &Transaction<'_>, at: &str, function: &str) -> Result<()> {
    let to = Destination::new(FUNCTIONS, at, function);
    tx.execute(
        "DELETE FROM gcp_eventarc_triggers WHERE project=? AND destination=?",
        params![PROJECT, to.stored()],
    )?;
    Ok(())
}

/// Removes the SQL triggers of the objects before the start creates them, as
/// a state file of an older version can have other ones.
pub fn unwatch(tx: &Transaction<'_>) -> rusqlite::Result<()> {
    for name in ["written", "replaced", "changed", "deleted"] {
        tx.execute(&format!("DROP TRIGGER IF EXISTS gcp_eventarc_{name}"), [])?;
    }
    Ok(())
}
