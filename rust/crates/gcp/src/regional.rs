//! What the Google APIs with resources in locations have in common: the
//! locations and the operations that report a change.
use crate::{
    PROJECT,
    front::{self, Result, missing},
    message::{Fields, Kind},
    moment, rest,
    retention::History,
};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Map, Value, json};
use tenka_sim_core::Host;

/// The regions of the simulator.
pub const REGIONS: &[&str] = &[
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
];
pub const PAGING: &[&str] = &["pageSize", "pageToken"];

/// How many operations of a service are kept.
const MOST_OPERATIONS: u32 = 50;

/// The methods of the locations and the operations, before those of the API.
macro_rules! methods {
    ($name:literal, $($own:expr),* $(,)?) => {
        &[
            ("GET locations", "projects.locations.list", concat!($name, ".locations.list"), $crate::regional::PAGING, 0),
            ("GET locations/*", "projects.locations.get", concat!($name, ".locations.get"), &[], 0),
            ("GET locations/*/operations", "projects.locations.operations.list", concat!($name, ".operations.list"), $crate::regional::PAGING, 0),
            ("GET locations/*/operations/*", "projects.locations.operations.get", concat!($name, ".operations.get"), &[], 0),
            $($own),*
        ]
    };
}
pub(crate) use methods;

/// An API with locations.
pub struct Regional {
    /// Its table of operations.
    pub history: History,
    /// The message type of the metadata of its operations.
    pub metadata: &'static str,
    pub locations: &'static [&'static str],
}

/// What an operation reports.
pub struct Change<'a> {
    pub verb: &'a str,
    pub target: &'a str,
    /// The message type of the response.
    pub kind: &'a str,
    pub response: Map<String, Value>,
    /// What the metadata of this service also has.
    pub more: Value,
}

/// The name of a resource in a location.
pub fn resource(location: &str, collection: &str, id: &str) -> String {
    format!("projects/{PROJECT}/locations/{location}/{collection}/{id}")
}

/// Whether an ID can be the one of an operation.
pub fn valid_operation(id: &str) -> bool {
    id.len() <= 74
        && id.strip_prefix("operation-").is_some_and(|rest| {
            !rest.is_empty()
                && rest
                    .bytes()
                    .all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f' | b'-'))
        })
}

/// A key that sorts the rows of a table from the last one.
pub fn newest_first(seq: i64) -> String {
    format!("{:019}", i64::MAX - seq)
}

/// Random hexadecimal digits.
pub fn hex(host: &dyn Host, digits: usize) -> Result<String> {
    let mut raw = vec![0; digits.div_ceil(2)];
    host.random(&mut raw)?;
    let mut text: String = raw.iter().map(|b| format!("{b:02x}")).collect();
    text.truncate(digits);
    Ok(text)
}

fn location(id: &str) -> Value {
    json!({
        "name": format!("projects/{PROJECT}/locations/{id}"),
        "locationId": id,
        "labels": {"cloud.googleapis.com/region": id},
    })
}

impl Regional {
    /// Answers the methods of the locations and the operations, None for
    /// those of the API itself.
    pub fn answer(&self, db: &Connection, call: &rest::Checked<'_>) -> Option<Result<Value>> {
        Some(match call.key() {
            "GET locations" => {
                let mut all = self.locations.to_vec();
                all.sort_unstable();
                front::list(
                    &call.query,
                    "locations",
                    100,
                    all,
                    |id| (*id).to_owned(),
                    |id| location(id),
                )
            }
            "GET locations/*" => Ok(location(&call.ids[0])),
            "GET locations/*/operations" => self.operations(db, call),
            "GET locations/*/operations/*" => self.operation(db, &call.ids[0], &call.ids[1]),
            _ => return None,
        })
    }

    fn operations(&self, db: &Connection, call: &rest::Checked<'_>) -> Result<Value> {
        let all = db
            .prepare(&format!(
                "SELECT seq, body FROM gcp_{}_operations WHERE project=? AND location=? ORDER BY seq DESC",
                self.history.service()
            ))?
            .query_map([PROJECT.get(), &call.ids[0]], |r| {
                Ok((r.get(0)?, r.get(1)?))
            })?
            .collect::<rusqlite::Result<Vec<(i64, String)>>>()?
            .into_iter()
            .map(|(seq, body)| Ok((seq, serde_json::from_str(&body)?)))
            .collect::<Result<Vec<(i64, Value)>>>()?;
        front::list(
            &call.query,
            "operations",
            100,
            all,
            |(seq, _)| newest_first(*seq),
            |(_, body)| body.clone(),
        )
    }

    fn operation(&self, db: &Connection, location: &str, id: &str) -> Result<Value> {
        let body: Option<String> = db
            .query_row(
                &format!(
                    "SELECT body FROM gcp_{}_operations WHERE project=? AND location=? AND id=?",
                    self.history.service()
                ),
                [PROJECT.get(), location, id],
                |r| r.get(0),
            )
            .optional()?;
        let body = body.ok_or_else(|| {
            let name = resource(location, "operations", id);
            missing(format!("The operation {name} does not exist."))
        })?;
        Ok(serde_json::from_str(&body)?)
    }

    /// Records an operation, which is done when the caller commits tx, and
    /// returns it.
    pub fn done(
        &self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        location: &str,
        change: Change<'_>,
    ) -> Result<Value> {
        let now = host.unix_nanos();
        let id = format!(
            "operation-{}-{}-{}-{}",
            now.div_euclid(1_000_000),
            hex(host, 13)?,
            hex(host, 8)?,
            hex(host, 8)?
        );
        let mut response = change.response;
        response.insert(
            "@type".into(),
            format!("type.googleapis.com/{}", change.kind).into(),
        );
        let mut metadata = json!({
            "@type": format!("type.googleapis.com/{}", self.metadata),
            "createTime": moment::stamp(now), "endTime": moment::stamp(now),
            "target": change.target, "verb": change.verb,
        });
        if let (Value::Object(all), Value::Object(more)) = (&mut metadata, change.more) {
            all.extend(more);
        }
        let body = json!({
            "name": resource(location, "operations", &id), "done": true,
            "response": response, "metadata": metadata,
        });
        tx.execute(
            &format!(
                "INSERT INTO gcp_{}_operations(project,location,id,body) VALUES(?,?,?,?)",
                self.history.service()
            ),
            params![PROJECT.get(), location, id, rest::go_json(&body)?],
        )?;
        self.history.newest(tx, PROJECT.get(), MOST_OPERATIONS)?;
        Ok(body)
    }
}

/// The message without its empty and unspecified members, as Go's types of the
/// Google APIs hold it.
pub fn trimmed(mut message: Map<String, Value>, fields: Fields) -> Map<String, Value> {
    message.retain(|name, v| match v {
        Value::String(text) => {
            let unspecified = fields.iter().any(|(field, kind)| {
                field == name && matches!(kind, Kind::Enum(_, names) if names[0] == text)
            });
            !text.is_empty() && !unspecified
        }
        Value::Object(members) => !members.is_empty(),
        Value::Array(items) => !items.is_empty(),
        Value::Bool(flag) => *flag,
        other => !other.is_null(),
    });
    message
}
