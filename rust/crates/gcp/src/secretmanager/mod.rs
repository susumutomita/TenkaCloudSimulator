//! Secret Manager v1 and Parameter Manager v1, which puts secrets into its
//! values. A value is in its own table, because it goes when its version is
//! destroyed while the version stays. What is due goes before every request.
mod parameters;
mod secrets;

use crate::front::{self, Method, Result, Service, exhausted, exists, precondition};
use crate::material::{self, Material, Table};
use crate::sealed::{Call, at, bytes, full, is_sum, micros, padded, text};
use crate::{PROJECT, message, moment};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, ToSql, Transaction, params};
use serde_json::{Map, Value, json};
use std::sync::Mutex;
use tenka_sim_core::{
    Host,
    id::random_text,
    schema::{Database, Result as Started},
};

const SECRETS: &str = "/secretmanager/v1/";
const PARAMETERS: &str = "/parametermanager/v1/";
/// Global resources have no location in Secret Manager and this one in
/// Parameter Manager.
const LOCATIONS: &[&str] = &tenka_sim_rules::gcp::catalog::LOCATIONS;

const MAX_METADATA: usize = 256 << 10;
const MAX_VALUES: i64 = 100;
const MAX_BYTES: i64 = 64 << 20;
const MAX_PAGE: usize = 1000;
/// The version of a secret or a parameter that was made last.
const LATEST: &str = "latest";
const NO_MEMBER: &str = "The simulator does not support this member.";
const WRONG_SUM: &str = "The checksum in payload.dataCrc32c does not match payload.data.";

fn service(prefix: &str) -> &'static Service {
    static SECRET: Service = Service {
        name: "Secret Manager",
        prefix: SECRETS,
        locations: LOCATIONS.split_at(1).1,
        methods: secrets::METHODS,
        unserved: secrets::UNSERVED,
        valid_id: secrets::valid_id,
    };
    static PARAMETER: Service = Service {
        name: "Parameter Manager",
        prefix: PARAMETERS,
        locations: LOCATIONS,
        methods: parameters::METHODS,
        unserved: &[],
        valid_id: |_, id| parameters::valid_id(id),
    };
    if prefix == SECRETS {
        &SECRET
    } else {
        &PARAMETER
    }
}

pub fn owns(path: &str) -> bool {
    path.starts_with(SECRETS) || path.starts_with(PARAMETERS)
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console": false, "project": PROJECT, "locations": service(SECRETS).locations,
        "reference": "/_simulator/docs/gcp-secret-manager.html",
        "endpoint": "/_simulator/providers/gcp/secretmanager/v1",
        "methods": service(SECRETS).ids(),
        "parameterEndpoint": "/_simulator/providers/gcp/parametermanager/v1",
        "parameterMethods": service(PARAMETERS).ids(),
    })))
}

pub fn handle(
    state: &Mutex<Database>,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let is_secret = request.uri().path().starts_with(SECRETS);
    let prefix = if is_secret { SECRETS } else { PARAMETERS };
    service(prefix).serve(subject, request, |call| {
        let call = Call {
            state,
            host,
            now: host.unix_nanos(),
            call,
            settle,
        };
        if is_secret {
            secrets::answer(&call)
        } else {
            parameters::answer(&call)
        }
    })
}

/// Destroys what became due while the simulator did not run.
pub fn bind(tx: &Transaction<'_>, host: &dyn Host) -> Started<()> {
    material::within(tx, |m| settle(&m, host))
        .map_err(|_| "what is due in Secret Manager could not be destroyed".into())
}

/// Deletes the secrets that have expired, with their versions and values, and
/// destroys the versions whose delay has passed.
fn settle(m: &Material<'_>, host: &dyn Host) -> Result<()> {
    let tx = m.transaction();
    let now = micros(host.unix_nanos());
    tx.execute("DELETE FROM gcp_secrets WHERE expires<=?", [now])?;
    tx.execute(
        "DELETE FROM gcp_secret_values WHERE version IN (SELECT seq FROM gcp_secret_versions WHERE destroy_at<=?)",
        [now],
    )?;
    tx.execute(
        "UPDATE gcp_secret_versions SET state='DESTROYED', destroyed=?1, destroy_at=NULL, etag=?2 WHERE destroy_at<=?1",
        params![now, new_etag(host)?],
    )?;
    Ok(())
}

/// The quotes belong to an etag.
fn new_etag(host: &dyn Host) -> Result<String> {
    Ok(format!("\"{}\"", &random_text(host)?[..14]))
}

/// Refuses a change of a resource that is not the one a caller saw.
fn check_etag(given: &str, stored: &str) -> Result<()> {
    if !given.is_empty() && given != stored {
        return Err(precondition(
            "The etag provided in the request does not match the resource's current etag. Please retry the whole read-modify-write with exponential backoff.",
        ));
    }
    Ok(())
}

/// A payload with its checksum.
fn payload(data: &[u8]) -> Value {
    json!({"data": padded(data), "dataCrc32c": message::crc32c(data).to_string()})
}
/// The rows of one owner, a secret or a parameter, for the bound of its values.
struct Owner {
    values: &'static str,
    versions: &'static str,
    parent: &'static str,
}

impl Owner {
    /// Refuses a value when those of its owner or all of them are at their bound.
    fn room(&self, tx: &Transaction<'_>, owner: i64, size: usize) -> Result<()> {
        let Self {
            values,
            versions,
            parent,
        } = self;
        let (own, stored): (i64, i64) = tx.query_row(
            &format!("SELECT coalesce(sum(o.{parent}=?), 0), coalesce(sum(length(v.data)), 0) FROM {values} v JOIN {versions} o ON o.seq=v.version"),
            [owner],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if own >= MAX_VALUES {
            return Err(exhausted(format!(
                "The simulator stores at most {MAX_VALUES} versions with a value of one {parent}. Destroy or delete one first."
            )));
        }
        if stored + size as i64 > MAX_BYTES {
            return Err(exhausted(format!(
                "The simulator stores at most {MAX_BYTES} bytes in the values of all versions. Destroy or delete one first."
            )));
        }
        Ok(())
    }
}

/// Stores a new secret or parameter within its bound.
fn insert_named(
    tx: &Transaction<'_>,
    table: &str,
    kind: &str,
    name: &str,
    columns: &str,
    values: [&dyn ToSql; 2],
) -> Result<i64> {
    const MOST: i64 = 100;
    let (stored, taken): (i64, i64) = tx.query_row(
        &format!("SELECT count(*), coalesce(sum(name=?), 0) FROM {table} WHERE project=?"),
        [name, PROJECT.get()],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if taken > 0 {
        return Err(exists(format!("{kind} [{}] already exists.", full(name))));
    }
    if stored >= MOST {
        return Err(exhausted(format!(
            "The simulator stores at most {MOST} of these. Delete one first."
        )));
    }
    Ok(tx.query_row(
        &format!("INSERT INTO {table}(project, name, spec, {columns}) VALUES(?,?,'{{}}',?,?) RETURNING seq"),
        params![PROJECT, name, values[0], values[1]],
        |r| r.get(0),
    )?)
}
