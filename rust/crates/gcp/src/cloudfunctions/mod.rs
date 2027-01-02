//! Cloud Functions v2 metadata for an already checked project and location.
//! The provider owns routing, request decoding and the transaction boundary.
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::{OptionalExtension, Transaction};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json, value::RawValue};
use std::collections::BTreeMap;
use tenka_sim_rules::gcp::cloudfunctions::{MetadataMask, page_size};

use crate::front::{Method, Service, unserved};
use crate::regional::{PAGING, locations};
use http::{Request, Response};

const REGIONS: [&str; 5] = [
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
];
// The API only lists its locations, so there is no method for one of them.
const METHODS: &[Method] = &[
    (
        "GET locations",
        "projects.locations.list",
        "cloudfunctions.locations.list",
        PAGING,
        0,
    ),
    (
        "GET locations/*/runtimes",
        "projects.locations.runtimes.list",
        "iam.permissions.none",
        &[],
        0,
    ),
];

const SERVICE: Service = Service {
    name: "Cloud Functions",
    prefix: "/cloudfunctions/v2/",
    locations: &REGIONS,
    methods: METHODS,
    unserved: &[],
    valid_id: |_, _| false,
};

pub fn handles(request: &Request<Vec<u8>>) -> bool {
    request.uri().path().starts_with(SERVICE.prefix)
}

pub fn capabilities() -> Value {
    json!({
        "console": false, "project": crate::PROJECT, "locations": SERVICE.locations,
        "endpoint": "/_simulator/providers/gcp/cloudfunctions/v2",
        "methods": SERVICE.ids(),
        "bounds": ["Read-only catalog. No deployment, execution or delivery."]
    })
}

pub fn handle(subject: &str, request: &Request<Vec<u8>>) -> Response<Vec<u8>> {
    SERVICE.serve(subject, request, |call| {
        if let Some(reply) = locations(SERVICE.locations, call)? {
            return Ok(reply);
        }
        match call.key() {
            "GET locations/*/runtimes" => Ok(runtimes()),
            _ => Err(unserved("Only catalog reads are available.")),
        }
    })
}

#[derive(Debug)]
pub enum Error {
    Invalid(&'static str),
    NotFound(String),
    Database(rusqlite::Error),
    StoredJson(serde_json::Error),
    MissingName,
}
impl From<rusqlite::Error> for Error {
    fn from(err: rusqlite::Error) -> Self {
        Self::Database(err)
    }
}
impl From<serde_json::Error> for Error {
    fn from(err: serde_json::Error) -> Self {
        Self::StoredJson(err)
    }
}
type Result<T> = std::result::Result<T, Error>;

pub fn runtimes() -> Value {
    json!({"runtimes":[{
        "name":"python312","displayName":"Python 3.12","stage":"GA","environment":"GEN_2",
        "deprecationDate":{"year":2028,"month":10,"day":2},
        "decommissionDate":{"year":2029,"month":4,"day":2}
    }]})
}

// Go writes these members in declaration order. Leave the nested configuration
// byte-for-byte intact, including source provenance and revision.
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Spec {
    name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    description: String,
    build_config: Box<RawValue>,
    service_config: Box<RawValue>,
    #[serde(skip_serializing_if = "Option::is_none")]
    event_trigger: Option<Box<RawValue>>,
    state: String,
    environment: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    labels: BTreeMap<String, String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    create_time: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    update_time: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    url: String,
    #[serde(flatten)]
    extra: BTreeMap<String, Value>,
}

pub struct Inventory<'a> {
    pub project: &'a str,
    pub location: &'a str,
}

impl Inventory<'_> {
    fn read(&self, tx: &Transaction<'_>, id: &str) -> Result<String> {
        tx.query_row(
            "SELECT spec FROM gcp_cloudfunctions_functions
            WHERE project=? AND location=? AND id=?",
            [self.project, self.location, id],
            |row| row.get(0),
        )
        .optional()?
        .ok_or_else(|| {
            Error::NotFound(format!(
                "The function projects/{}/locations/{}/functions/{id} does not exist.",
                self.project, self.location
            ))
        })
    }

    pub fn get(&self, tx: &Transaction<'_>, id: &str) -> Result<Value> {
        Ok(serde_json::from_str(&self.read(tx, id)?)?)
    }

    pub fn list(&self, tx: &Transaction<'_>, size: &str, token: &str) -> Result<Value> {
        let limit = page_size(size).map_err(Error::Invalid)?;
        let invalid = || Error::Invalid("The page token is not one of this list.");
        let raw = URL_SAFE_NO_PAD.decode(token).map_err(|_| invalid())?;
        let after = if token.is_empty() {
            &[][..]
        } else {
            raw.strip_prefix(b"functions\n").ok_or_else(invalid)?
        };
        let mut stmt = tx.prepare(
            "SELECT spec FROM gcp_cloudfunctions_functions
            WHERE project=? AND location=? ORDER BY id",
        )?;
        let mut rows = stmt.query([self.project, self.location])?;
        let mut reply = json!({});
        let mut functions = Vec::new();
        let mut last = String::new();
        while let Some(row) = rows.next()? {
            let spec: Value = serde_json::from_str(&row.get::<_, String>(0)?)?;
            let name = spec["name"].as_str().ok_or(Error::MissingName)?;
            if name.as_bytes() <= after {
                continue;
            }
            if functions.len() == limit {
                reply["nextPageToken"] =
                    json!(URL_SAFE_NO_PAD.encode(format!("functions\n{last}")));
                break;
            }
            last = name.to_owned();
            functions.push(spec);
        }
        if !functions.is_empty() {
            reply["functions"] = Value::Array(functions);
        }
        Ok(reply)
    }

    /// Apply an explicit metadata mask to an existing settled function. Labels
    /// come from the checked REST decoder and the timestamp from the request.
    /// The caller must record UPDATE_FUNCTION with the returned spec in this
    /// same transaction before commit. This is not the HTTP operation reply.
    pub fn update_metadata(
        &self,
        tx: &Transaction<'_>,
        id: &str,
        mask: MetadataMask,
        description: String,
        labels: BTreeMap<String, String>,
        stamp: &str,
    ) -> Result<Value> {
        let mut spec: Spec = serde_json::from_str(&self.read(tx, id)?)?;
        mask.merge(&mut spec.description, &mut spec.labels, description, labels)
            .map_err(Error::Invalid)?;
        spec.update_time = stamp.into();
        // Match encoding/json's HTML-safe string escaping.
        let stored = serde_json::to_string(&spec)?
            .replace('&', "\\u0026")
            .replace('<', "\\u003c")
            .replace('>', "\\u003e")
            .replace('\u{2028}', "\\u2028")
            .replace('\u{2029}', "\\u2029");
        tx.execute(
            "UPDATE gcp_cloudfunctions_functions SET spec=?
             WHERE project=? AND location=? AND id=?",
            [stored.as_str(), self.project, self.location, id],
        )?;
        Ok(serde_json::from_str(&stored)?)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn metadata_preserves_revision_and_rolls_back_with_the_operation() {
        let mut db = rusqlite::Connection::open_in_memory().unwrap();
        let ddl = include_str!("../../../../generated/schema/default.sql")
            .split(';')
            .find(|sql| {
                sql.trim_start()
                    .starts_with("CREATE TABLE gcp_cloudfunctions_functions(")
            })
            .unwrap();
        db.execute(ddl, []).unwrap();
        let original = r#"{"name":"projects/demo/locations/us-east1/functions/echo","buildConfig":{"runtime":"python312"},"serviceConfig":{"revision":"echo-00007"},"state":"ACTIVE","environment":"GEN_2","labels":{"stage":"test"}}"#;
        db.execute(
            "INSERT INTO gcp_cloudfunctions_functions(project,location,id,spec,code,kind,entry,revision)
             VALUES('demo','us-east1','echo',?,x'','http','echo',7)",
            [original],
        ).unwrap();
        let inventory = Inventory {
            project: "demo",
            location: "us-east1",
        };
        let tx = db.transaction().unwrap();
        let changed = inventory
            .update_metadata(
                &tx,
                "echo",
                MetadataMask::Description,
                "new".into(),
                BTreeMap::new(),
                "2027-01-01T00:00:00Z",
            )
            .unwrap();
        assert_eq!(changed["labels"]["stage"], "test");
        assert_eq!(changed["serviceConfig"]["revision"], "echo-00007");
        assert_eq!(inventory.get(&tx, "echo").unwrap()["description"], "new");
        let revision: i64 = tx
            .query_row(
                "SELECT revision FROM gcp_cloudfunctions_functions",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(revision, 7);
        tx.rollback().unwrap();
        let tx = db.transaction().unwrap();
        assert_eq!(inventory.read(&tx, "echo").unwrap(), original);
    }
}
