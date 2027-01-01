//! What the APIs with resources in locations have in common: the locations and
//! the operations that report a change. The table of the operations of a
//! service is gcp_{name}_operations.
use crate::front::{self, Result, missing};
use crate::rest::{Checked, go_json};
use crate::{PROJECT, moment, retention::History};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Map, Value, json};
use tenka_sim_core::{Host, id::random_hex};

/// How many operations of a service are kept.
const MOST_OPERATIONS: u32 = 50;
const MOST_PAGE: usize = 100;
pub const PAGING: &[&str] = &["pageSize", "pageToken"];

/// An API with locations.
pub struct Regional {
    /// The first part of its IAM permissions, such as workflows.
    pub name: &'static str,
    /// The message type of the metadata of its operations.
    pub metadata: &'static str,
    pub locations: &'static [&'static str],
    pub history: History,
}

/// The methods of an API with locations: those of the locations and the
/// operations, and then its own.
#[macro_export]
macro_rules! regional_methods {
    ($name:literal, [$($own:expr),* $(,)?]) => {
        &[
            ("GET locations", "projects.locations.list", concat!($name, ".locations.list"), $crate::regional::PAGING, 0),
            ("GET locations/*", "projects.locations.get", concat!($name, ".locations.get"), &[], 0),
            ("GET locations/*/operations", "projects.locations.operations.list", concat!($name, ".operations.list"), $crate::regional::PAGING, 0),
            ("GET locations/*/operations/*", "projects.locations.operations.get", concat!($name, ".operations.get"), &[], 0),
            $($own),*
        ]
    };
}

/// What an operation reports.
pub struct Change<'a> {
    pub verb: &'a str,
    pub target: &'a str,
    /// The message type of the response.
    pub kind: &'a str,
    /// An object.
    pub response: Value,
    /// Members of the metadata that only this service has.
    pub more: Map<String, Value>,
}

/// The name of a resource in a location.
pub fn resource(location: &str, collection: &str, id: &str) -> String {
    format!("projects/{PROJECT}/locations/{location}/{collection}/{id}")
}

/// Whether an ID can be the one of an operation.
pub fn is_operation(id: &str) -> bool {
    id.len() <= 100
        && id.strip_prefix("operation-").is_some_and(|rest| {
            (1..=64).contains(&rest.len())
                && rest
                    .bytes()
                    .all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f' | b'-'))
        })
}

/// A key that sorts the rows of a table from the last one.
pub fn newest_first(seq: i64) -> String {
    format!("{:019}", i64::MAX - seq)
}

fn location(id: &str) -> Value {
    json!({
        "name": format!("projects/{PROJECT}/locations/{id}"), "locationId": id,
        "labels": {"cloud.googleapis.com/region": id},
    })
}

/// The answer about the locations of an API without operations, None for every
/// other method.
pub fn locations(served: &[&'static str], call: &Checked<'_>) -> Result<Option<Value>> {
    Ok(match call.key() {
        "GET locations" => {
            let mut all = served.to_vec();
            all.sort_unstable();
            let key = |id: &&str| (*id).to_owned();
            let shown = |id: &&str| location(id);
            Some(front::list(
                &call.query,
                "locations",
                MOST_PAGE,
                all,
                key,
                shown,
            )?)
        }
        "GET locations/*" => Some(location(&call.ids[0])),
        _ => None,
    })
}

impl Regional {
    fn table(&self) -> String {
        format!("gcp_{}_operations", self.name)
    }

    /// The answer to one of the methods that regional_methods adds, None for
    /// every other one.
    pub fn answer(&self, tx: &Transaction<'_>, call: &Checked<'_>) -> Result<Option<Value>> {
        Ok(Some(match call.key() {
            "GET locations" => {
                let mut all = self.locations.to_vec();
                all.sort_unstable();
                let key = |id: &&str| (*id).to_owned();
                front::list(&call.query, "locations", MOST_PAGE, all, key, |id| {
                    location(id)
                })?
            }
            "GET locations/*" => location(&call.ids[0]),
            "GET locations/*/operations" => {
                let all: Vec<(i64, String)> = tx
                    .prepare(&format!(
                        "SELECT seq, body FROM {} WHERE project=? AND location=? ORDER BY seq DESC",
                        self.table()
                    ))?
                    .query_map([PROJECT.get(), &call.ids[0]], |r| {
                        Ok((r.get(0)?, r.get(1)?))
                    })?
                    .collect::<rusqlite::Result<_>>()?;
                let all = all
                    .into_iter()
                    .map(|(seq, body)| Ok((seq, serde_json::from_str(&body)?)))
                    .collect::<Result<Vec<(i64, Value)>>>()?;
                let key = |row: &(i64, Value)| newest_first(row.0);
                front::list(&call.query, "operations", MOST_PAGE, all, key, |row| {
                    row.1.clone()
                })?
            }
            "GET locations/*/operations/*" => {
                let (place, id) = (&call.ids[0], &call.ids[1]);
                let body: Option<String> = tx
                    .query_row(
                        &format!(
                            "SELECT body FROM {} WHERE project=? AND location=? AND id=?",
                            self.table()
                        ),
                        [PROJECT.get(), place, id],
                        |r| r.get(0),
                    )
                    .optional()?;
                let body = body.ok_or_else(|| {
                    missing(format!(
                        "The operation {} does not exist.",
                        resource(place, "operations", id)
                    ))
                })?;
                serde_json::from_str(&body)?
            }
            _ => return Ok(None),
        }))
    }

    /// Records an operation, which is done when the caller commits, and returns it.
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
            now / 1_000_000,
            &random_hex::<7>(host)?[..13],
            random_hex::<4>(host)?,
            random_hex::<4>(host)?
        );
        let typed = |kind: &str| json!(format!("type.googleapis.com/{kind}"));
        let mut response = change.response;
        response["@type"] = typed(change.kind);
        let time = moment::stamp(now);
        let mut metadata = json!({
            "@type": typed(self.metadata), "createTime": time, "endTime": time,
            "target": change.target, "verb": change.verb,
        });
        for (name, value) in change.more {
            metadata[name] = value;
        }
        let body = json!({
            "name": resource(location, "operations", &id), "done": true,
            "response": response, "metadata": metadata,
        });
        let table = self.table();
        tx.execute(
            &format!("INSERT INTO {table}(project,location,id,body) VALUES(?,?,?,?)"),
            params![PROJECT, location, id, go_json(&body)?],
        )?;
        self.history.newest(tx, PROJECT.get(), MOST_OPERATIONS)?;
        Ok(body)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::front::Method;

    #[test]
    fn names_of_operations_and_methods() {
        assert!(is_operation(
            "operation-1767323045123-0a1b2c3d4e5f6-01234567-89abcdef"
        ));
        for id in ["operation-", "operation-G", "operations-1", ""] {
            assert!(!is_operation(id), "{id}");
        }
        assert!(newest_first(2) < newest_first(1));
        const METHODS: &[Method] = regional_methods!("none", []);
        assert_eq!(METHODS[3].2, "none.operations.get");
    }
}
