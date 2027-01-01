//! A bounded native subset of the Certificate Authority Service v1. The
//! certificates and revocation lists are real: any X.509 tool verifies them.
//! The key of an authority is plaintext in the state file and leaves it when
//! the authority is deleted for good.
mod authorities;
mod certificates;
mod messages;
mod policy;
mod revocation;
mod store;
mod x509;

use crate::front::{
    self, Fault, Method, Result, Service, exhausted, exists, missing, precondition, wrong,
};
use crate::material::{self, Material, Table};
use crate::message::{self, Fields};
use crate::retention::History;
use crate::sealed::{Call, Line, at, full, micros};
use crate::{PROJECT, moment};
use http::{Request, Response};
use messages::*;
use rusqlite::{Connection, ToSql, Transaction, params};
use serde::{Serialize, de::DeserializeOwned};
use serde_json::{Map, Value, json};
use std::collections::BTreeMap;
use std::sync::Mutex;
use tenka_sim_core::{
    Host,
    id::random_text,
    schema::{Database, Result as Started},
};
use x509::{Certificate, Template};

const PREFIX: &str = "/privateca/v1/";
const SECOND: i128 = 1_000_000_000;
const DAY: i128 = 24 * 3600 * SECOND;
/// Of a start that a pool or a caller moves back.
const MOST_BACKDATE: i128 = 2 * DAY;
/// Of a deleted authority, and of one that is not activated.
const GRACE: i128 = 30 * DAY;
const MAX_BODY: usize = 64 << 10;
const MAX_PAGE: usize = 100;
const KEPT_OPERATIONS: u32 = 100;
const DEVOPS: &str = "DEVOPS";
const NO_MEMBER: &str = "The simulator does not support this member. It publishes nothing at a URL, uses no key of Cloud KMS and evaluates no CEL.";

static LINE: Line = Line::new();

macro_rules! path {
    (pools $($rest:literal)?) => { concat!("locations/*/caPools", $($rest)?) };
    (authorities $($rest:literal)?) => { concat!("locations/*/caPools/*/certificateAuthorities", $($rest)?) };
    (lists $($rest:literal)?) => { concat!("locations/*/caPools/*/certificateAuthorities/*/certificateRevocationLists", $($rest)?) };
    (certificates $($rest:literal)?) => { concat!("locations/*/caPools/*/certificates", $($rest)?) };
    (templates $($rest:literal)?) => { concat!("locations/*/certificateTemplates", $($rest)?) };
    (operations $($rest:literal)?) => { concat!("locations/*/operations", $($rest)?) };
}
macro_rules! id {
    (pools $id:literal) => {
        concat!("projects.locations.caPools.", $id)
    };
    (authorities $id:literal) => {
        concat!("projects.locations.caPools.certificateAuthorities.", $id)
    };
    (lists $id:literal) => {
        concat!(
            "projects.locations.caPools.certificateAuthorities.certificateRevocationLists.",
            $id
        )
    };
    (certificates $id:literal) => {
        concat!("projects.locations.caPools.certificates.", $id)
    };
    (templates $id:literal) => {
        concat!("projects.locations.certificateTemplates.", $id)
    };
    (operations $id:literal) => {
        concat!("projects.locations.operations.", $id)
    };
}
macro_rules! methods {
    ($(($verb:literal, $of:ident $($rest:literal)?, $id:literal, $permission:literal, $query:expr, $body:expr)),* $(,)?) => {
        &[$((
            concat!($verb, " ", path!($of $($rest)?)),
            id!($of $id),
            concat!("privateca.", $permission),
            $query,
            $body,
        )),*]
    };
}

const PAGE: &[&str] = &["pageSize", "pageToken"];
const MASK: &[&str] = &["updateMask"];
const DELETE: &[&str] = &[
    "skipGracePeriod",
    "ignoreActiveCertificates",
    "ignoreDependentResources",
];
const ISSUE: &[&str] = &[
    "certificateId",
    "issuingCertificateAuthorityId",
    "validateOnly",
];
#[rustfmt::skip]
const METHODS: &[Method] = methods![
    ("POST", pools, "create", "caPools.create", &["caPoolId"], MAX_BODY),
    ("GET", pools "/*", "get", "caPools.get", &[], 0),
    ("GET", pools, "list", "caPools.list", PAGE, 0),
    ("PATCH", pools "/*", "patch", "caPools.update", MASK, MAX_BODY),
    ("DELETE", pools "/*", "delete", "caPools.delete", &["ignoreDependentResources"], 0),
    ("POST", pools "/*:fetchCaCerts", "fetchCaCerts", "caPools.get", &[], MAX_BODY),
    ("POST", authorities, "create", "certificateAuthorities.create", &["certificateAuthorityId"], MAX_BODY),
    ("GET", authorities "/*", "get", "certificateAuthorities.get", &[], 0),
    ("GET", authorities, "list", "certificateAuthorities.list", PAGE, 0),
    ("GET", authorities "/*:fetch", "fetch", "certificateAuthorities.get", &[], 0),
    ("PATCH", authorities "/*", "patch", "certificateAuthorities.update", MASK, MAX_BODY),
    ("POST", authorities "/*:activate", "activate", "certificateAuthorities.update", &[], MAX_BODY),
    ("POST", authorities "/*:enable", "enable", "certificateAuthorities.update", &[], MAX_BODY),
    ("POST", authorities "/*:disable", "disable", "certificateAuthorities.update", &[], MAX_BODY),
    ("POST", authorities "/*:undelete", "undelete", "certificateAuthorities.update", &[], MAX_BODY),
    ("DELETE", authorities "/*", "delete", "certificateAuthorities.delete", DELETE, 0),
    ("GET", lists "/*", "get", "certificateRevocationLists.get", &[], 0),
    ("GET", lists, "list", "certificateRevocationLists.list", PAGE, 0),
    ("POST", certificates, "create", "certificates.create", ISSUE, MAX_BODY),
    ("GET", certificates "/*", "get", "certificates.get", &[], 0),
    ("GET", certificates, "list", "certificates.list", PAGE, 0),
    ("PATCH", certificates "/*", "patch", "certificates.update", MASK, MAX_BODY),
    ("POST", certificates "/*:revoke", "revoke", "certificates.update", &[], MAX_BODY),
    ("POST", templates, "create", "certificateTemplates.create", &["certificateTemplateId"], MAX_BODY),
    ("GET", templates "/*", "get", "certificateTemplates.get", &[], 0),
    ("GET", templates, "list", "certificateTemplates.list", PAGE, 0),
    ("PATCH", templates "/*", "patch", "certificateTemplates.update", MASK, MAX_BODY),
    ("DELETE", templates "/*", "delete", "certificateTemplates.delete", &[], 0),
    ("GET", operations "/*", "get", "operations.get", &[], 0),
    ("GET", operations, "list", "operations.list", PAGE, 0),
];

static SERVICE: Service = Service {
    name: "Certificate Authority Service",
    prefix: PREFIX,
    locations: tenka_sim_rules::gcp::catalog::LOCATIONS.split_at(1).1,
    methods: METHODS,
    unserved: &[(
        "POST locations/*/operations/*:cancel",
        "Every operation of the simulator is done when it is returned.",
    )],
    valid_id: |_, id| is_id(id),
};

fn is_id(id: &str) -> bool {
    let is_word = |b: u8| b.is_ascii_alphanumeric() || b == b'_' || b == b'-';
    (1..=63).contains(&id.len()) && id.bytes().all(is_word)
}

pub fn owns(path: &str) -> bool {
    path.starts_with(PREFIX)
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console": false, "project": PROJECT, "locations": SERVICE.locations,
        "reference": "/_simulator/docs/gcp-certificate-authority-service.html",
        "endpoint": "/_simulator/providers/gcp/privateca/v1", "methods": SERVICE.ids(),
    })))
}

pub fn handle(
    state: &Mutex<Database>,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    SERVICE.serve(subject, request, |call| {
        let c = Call {
            state,
            host,
            now: host.unix_nanos(),
            call,
            settle,
        };
        let id = SERVICE.id(call);
        let (of, verb) = id.rsplit_once('.').unwrap_or_default();
        let of = of.rsplit('.').next().unwrap_or_default();
        match (of, verb) {
            ("caPools", "create") => policy::create::<CaPool>(&c),
            ("caPools", "get") => policy::get::<CaPool>(&c),
            ("caPools", "list") => policy::list::<CaPool>(&c),
            ("caPools", "patch") => policy::patch::<CaPool>(&c),
            ("caPools", "delete") => policy::remove::<CaPool>(&c),
            ("caPools", "fetchCaCerts") => authorities::fetch_chains(&c),
            ("certificateTemplates", "create") => policy::create::<CertificateTemplate>(&c),
            ("certificateTemplates", "get") => policy::get::<CertificateTemplate>(&c),
            ("certificateTemplates", "list") => policy::list::<CertificateTemplate>(&c),
            ("certificateTemplates", "patch") => policy::patch::<CertificateTemplate>(&c),
            ("certificateTemplates", "delete") => policy::remove::<CertificateTemplate>(&c),
            ("certificateAuthorities", "create") => authorities::create(&c),
            ("certificateAuthorities", "get") => authorities::get(&c),
            ("certificateAuthorities", "list") => authorities::list(&c),
            ("certificateAuthorities", "fetch") => authorities::fetch_request(&c),
            ("certificateAuthorities", "patch") => authorities::patch(&c),
            ("certificateAuthorities", "activate") => authorities::activate(&c),
            ("certificateAuthorities", "enable") => authorities::enable(&c),
            ("certificateAuthorities", "disable") => authorities::disable(&c),
            ("certificateAuthorities", "undelete") => authorities::undelete(&c),
            ("certificateAuthorities", "delete") => authorities::delete(&c),
            ("certificateRevocationLists", "get") => revocation::get(&c),
            ("certificateRevocationLists", "list") => revocation::list(&c),
            ("certificates", "create") => certificates::create(&c),
            ("certificates", "get") => certificates::get(&c),
            ("certificates", "list") => certificates::list(&c),
            ("certificates", "patch") => certificates::patch(&c),
            ("certificates", "revoke") => revocation::revoke(&c),
            ("operations", "get") => store::get_operation(&c),
            ("operations", "list") => store::list_operations(&c),
            _ => Err("a method without an answer".into()),
        }
    })
}

/// Removes the authorities whose grace period ended while the simulator did not
/// run.
pub fn bind(tx: &Transaction<'_>, host: &dyn Host) -> Started<()> {
    material::within(tx, |m| settle(&m, host))
        .map_err(|_| "the deleted authorities could not be removed".into())
}

/// Removes the authorities whose grace period has ended, with their keys.
fn settle(m: &Material<'_>, host: &dyn Host) -> Result<()> {
    m.transaction().execute(
        "DELETE FROM gcp_ca_authorities WHERE purge_at<=?",
        [micros(host.unix_nanos())],
    )?;
    Ok(())
}

/// The name of a resource with these IDs in these collections.
fn name(collections: &[&str], ids: &[String]) -> String {
    let parts = collections.iter().zip(ids);
    let path: String = parts.map(|(c, id)| format!("/{c}/{id}")).collect();
    full(&path[1..])
}
const AUTHORITY: &[&str] = &["locations", "caPools", "certificateAuthorities"];
const CERTIFICATE: &[&str] = &["locations", "caPools", "certificates"];

/// The IDs in the name of a resource of the project.
fn ids(name: &str, collections: &[&str]) -> Option<Vec<String>> {
    if name.len() > 512 {
        return None;
    }
    let mut parts = name.split('/');
    if parts.next() != Some("projects") || parts.next() != Some(PROJECT.get()) {
        return None;
    }
    let mut found = Vec::new();
    for collection in collections {
        if parts.next() != Some(collection) {
            return None;
        }
        found.push(parts.next()?.to_owned());
    }
    parts.next().is_none().then_some(found)
}

fn not_found(name: &str) -> Fault {
    missing(format!("Resource '{name}' was not found."))
}
fn taken(name: &str) -> Fault {
    exists(format!("Resource '{name}' already exists."))
}

/// The ID that a create method takes in its query.
fn new_id<'a>(c: &'a Call<'_>, parameter: &str) -> Result<&'a str> {
    let id = c.query(parameter);
    if !is_id(id) {
        return Err(wrong(format!(
            "{parameter} must have 1 to 63 letters, digits, underscores and dashes."
        )));
    }
    Ok(id)
}

fn flag(c: &Call<'_>, parameter: &str) -> Result<bool> {
    match c.query(parameter) {
        "true" => Ok(true),
        "" | "false" => Ok(false),
        _ => Err(wrong(format!("{parameter} must be true or false."))),
    }
}

/// The new state of the target of an operation, with its message type.
type Changed = (Value, &'static str);

/// Runs a change whose API method returns a long-running operation. Here it is
/// done at once. work returns the name of its target and the new state of it,
/// or nothing after the target is gone.
fn operate(
    c: &Call<'_>,
    verb: &str,
    work: impl FnOnce(&Material<'_>) -> Result<(String, Option<Changed>)>,
) -> Result<Value> {
    c.transact(|m| {
        let (target, changed) = work(m)?;
        let response = match changed {
            Some((mut state, kind)) => {
                state["@type"] = format!("{TYPE}{kind}").into();
                state
            }
            None => json!({"@type": "type.googleapis.com/google.protobuf.Empty"}),
        };
        let (tx, location) = (m.transaction(), &c.call.ids[0]);
        let id = format!("operation-{}", random_text(c.host)?);
        let now = moment::stamp(c.now);
        let operation = json!({
            "name": full(&format!("locations/{location}/operations/{id}")), "done": true, "response": response,
            "metadata": {"@type": format!("{TYPE}OperationMetadata"), "createTime": now, "endTime": now,
                "target": target, "verb": verb, "apiVersion": "v1"},
        });
        tx.execute(
            "INSERT INTO gcp_ca_operations(project, location, id, document) VALUES(?,?,?,?)",
            params![PROJECT, location, id, operation.to_string()],
        )?;
        History::PrivateCa.newest(tx, PROJECT.get(), KEPT_OPERATIONS)?;
        Ok(operation)
    })
}
const TYPE: &str = "type.googleapis.com/google.cloud.security.privateca.v1.";

/// The reply of a list method, of items by their IDs.
fn listed(c: &Call<'_>, member: &str, all: Vec<(String, Value)>) -> Result<Value> {
    let shown = |item: &(String, Value)| item.1.clone();
    front::list(&c.call.query, member, MAX_PAGE, all, |i| i.0.clone(), shown)
}
