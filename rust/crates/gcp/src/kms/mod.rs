//! A bounded native subset of Cloud KMS v1. Keys are real: what one encrypts
//! only it decrypts, and other tools verify its signatures. Their material
//! leaves the state file when a version is destroyed.
mod crypto;
mod keys;
mod store;

use crate::front::{Method, Result, Service};
use crate::material::{self, Material, Table};
use crate::sealed::{Call, Line, at, bytes, full, is_sum, micros, padded, text};
use crate::{PROJECT, message, moment};
use http::{Request, Response};
use rusqlite::{Connection, Transaction, params};
use serde_json::{Map, Value, json};
use std::sync::Mutex;
use tenka_sim_core::{
    Host,
    schema::{Database, Result as Started},
};

const PREFIX: &str = "/cloudkms/v1/";
const MAX_PAGE: usize = 1000;
const MAX_RESOURCE_BODY: usize = 32 << 10;
/// Two texts of the most data in base64.
const MAX_DATA_BODY: usize = 256 << 10;
const NO_MEMBER: &str = "The simulator does not support this member.";

static LINE: Line = Line::new();

macro_rules! path {
    (rings $($rest:literal)?) => { concat!("locations/*/keyRings", $($rest)?) };
    (keys $($rest:literal)?) => { concat!("locations/*/keyRings/*/cryptoKeys", $($rest)?) };
    (versions $($rest:literal)?) => { concat!("locations/*/keyRings/*/cryptoKeys/*/cryptoKeyVersions", $($rest)?) };
}
macro_rules! id {
    (rings $id:literal) => {
        concat!("projects.locations.keyRings.", $id)
    };
    (keys $id:literal) => {
        concat!("projects.locations.keyRings.cryptoKeys.", $id)
    };
    (versions $id:literal) => {
        concat!(
            "projects.locations.keyRings.cryptoKeys.cryptoKeyVersions.",
            $id
        )
    };
}
macro_rules! methods {
    ($(($verb:literal, $of:ident $($rest:literal)?, $in:ident $id:literal, $permission:literal, $query:expr, $body:expr)),* $(,)?) => {
        &[$((
            concat!($verb, " ", path!($of $($rest)?)),
            id!($in $id),
            concat!("cloudkms.", $permission),
            $query,
            $body,
        )),*]
    };
}

const PAGE: &[&str] = &["pageSize", "pageToken"];
const MASK: &[&str] = &["updateMask"];
#[rustfmt::skip]
const METHODS: &[Method] = methods![
    ("POST", rings, rings "create", "keyRings.create", &["keyRingId"], MAX_RESOURCE_BODY),
    ("GET", rings "/*", rings "get", "keyRings.get", &[], 0),
    ("GET", rings, rings "list", "keyRings.list", PAGE, 0),
    ("POST", keys, keys "create", "cryptoKeys.create", &["cryptoKeyId", "skipInitialVersionCreation"], MAX_RESOURCE_BODY),
    ("GET", keys "/*", keys "get", "cryptoKeys.get", &[], 0),
    ("GET", keys, keys "list", "cryptoKeys.list", PAGE, 0),
    ("PATCH", keys "/*", keys "patch", "cryptoKeys.update", MASK, MAX_RESOURCE_BODY),
    ("POST", keys "/*:updatePrimaryVersion", keys "updatePrimaryVersion", "cryptoKeys.update", &[], MAX_RESOURCE_BODY),
    ("POST", keys "/*:encrypt", keys "encrypt", "cryptoKeyVersions.useToEncrypt", &[], MAX_DATA_BODY),
    ("POST", versions "/*:encrypt", keys "encrypt", "cryptoKeyVersions.useToEncrypt", &[], MAX_DATA_BODY),
    ("POST", keys "/*:decrypt", keys "decrypt", "cryptoKeyVersions.useToDecrypt", &[], MAX_DATA_BODY),
    ("POST", versions, versions "create", "cryptoKeyVersions.create", &[], MAX_RESOURCE_BODY),
    ("GET", versions "/*", versions "get", "cryptoKeyVersions.get", &[], 0),
    ("GET", versions, versions "list", "cryptoKeyVersions.list", PAGE, 0),
    ("PATCH", versions "/*", versions "patch", "cryptoKeyVersions.update", MASK, MAX_RESOURCE_BODY),
    ("POST", versions "/*:destroy", versions "destroy", "cryptoKeyVersions.destroy", &[], MAX_RESOURCE_BODY),
    ("POST", versions "/*:restore", versions "restore", "cryptoKeyVersions.restore", &[], MAX_RESOURCE_BODY),
    ("GET", versions "/*/publicKey", versions "getPublicKey", "cryptoKeyVersions.viewPublicKey", &["publicKeyFormat"], 0),
    ("POST", versions "/*:asymmetricSign", versions "asymmetricSign", "cryptoKeyVersions.useToSign", &[], MAX_DATA_BODY),
    ("POST", versions "/*:asymmetricDecrypt", versions "asymmetricDecrypt", "cryptoKeyVersions.useToDecrypt", &[], MAX_DATA_BODY),
    ("POST", versions "/*:macSign", versions "macSign", "cryptoKeyVersions.useToSign", &[], MAX_DATA_BODY),
    ("POST", versions "/*:macVerify", versions "macVerify", "cryptoKeyVersions.useToVerify", &[], MAX_DATA_BODY),
    ("POST", versions "/*:rawEncrypt", versions "rawEncrypt", "cryptoKeyVersions.useToEncrypt", &[], MAX_DATA_BODY),
    ("POST", versions "/*:rawDecrypt", versions "rawDecrypt", "cryptoKeyVersions.useToDecrypt", &[], MAX_DATA_BODY),
];

const NO_HARDWARE: &str =
    "The simulator does not serve this method: it has no hardware, imported or external keys.";
const KEPT: &str = "The simulator does not delete key rings, keys and versions. Destroy a version to erase its material.";
#[rustfmt::skip]
const UNSERVED: &[(&str, &str)] = &[
    ("POST locations/*:generateRandomBytes", "The simulator does not serve this method: Cloud KMS makes these bytes in hardware only, which the simulator does not have."),
    (concat!("POST ", path!(versions ":import")), NO_HARDWARE),
    (concat!("POST ", path!(versions "/*:decapsulate")), "The simulator has no keys for key encapsulation."),
    (concat!("POST ", path!(rings "/*/importJobs")), NO_HARDWARE),
    (concat!("GET ", path!(rings "/*/importJobs")), NO_HARDWARE),
    ("POST locations/*/ekmConnections", NO_HARDWARE),
    ("GET locations/*/ekmConnections", NO_HARDWARE),
    (concat!("DELETE ", path!(rings "/*")), KEPT),
    (concat!("DELETE ", path!(keys "/*")), KEPT),
    (concat!("DELETE ", path!(versions "/*")), KEPT),
];

static SERVICE: Service = Service {
    name: "Cloud KMS",
    prefix: PREFIX,
    locations: &tenka_sim_rules::gcp::catalog::LOCATIONS,
    methods: METHODS,
    unserved: UNSERVED,
    valid_id: |collection, id| {
        if collection == "cryptoKeyVersions" {
            is_number(id)
        } else {
            is_id(id)
        }
    },
};

fn is_number(id: &str) -> bool {
    (1..=9).contains(&id.len()) && !id.starts_with('0') && id.bytes().all(|b| b.is_ascii_digit())
}
fn is_id(id: &str) -> bool {
    let is_word = |b: u8| b.is_ascii_alphanumeric() || b == b'_' || b == b'-';
    (1..=63).contains(&id.len()) && id.bytes().all(is_word)
}

pub fn owns(path: &str) -> bool {
    path.starts_with(PREFIX)
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    let mut methods = SERVICE.ids();
    methods.dedup(); // Encrypt has two paths.
    Ok(Some(json!({
        "console": false, "project": PROJECT, "locations": SERVICE.locations,
        "reference": "/_simulator/docs/gcp-kms.html",
        "endpoint": "/_simulator/providers/gcp/cloudkms/v1", "methods": methods,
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
            settle: store::settle,
        };
        let id = SERVICE.id(call);
        let id = id.trim_start_matches("projects.locations.keyRings.");
        let of_versions = "cryptoKeys.cryptoKeyVersions.";
        match (id, id.strip_prefix(of_versions)) {
            ("create", _) => keys::create_ring(&c),
            ("get", _) => keys::get_ring(&c),
            ("list", _) => keys::list_rings(&c),
            ("cryptoKeys.create", _) => keys::create_key(&c),
            ("cryptoKeys.get", _) => keys::get_key(&c),
            ("cryptoKeys.list", _) => keys::list_keys(&c),
            ("cryptoKeys.patch", _) => keys::patch_key(&c),
            ("cryptoKeys.updatePrimaryVersion", _) => keys::update_primary(&c),
            ("cryptoKeys.encrypt", _) => crypto::encrypt(&c),
            ("cryptoKeys.decrypt", _) => crypto::decrypt(&c),
            (_, Some("create")) => keys::create_version(&c),
            (_, Some("get")) => keys::get_version(&c),
            (_, Some("list")) => keys::list_versions(&c),
            (_, Some("patch")) => keys::patch_version(&c),
            (_, Some("destroy")) => keys::destroy_version(&c),
            (_, Some("restore")) => keys::restore_version(&c),
            (_, Some("getPublicKey")) => crypto::public_key(&c),
            (_, Some("asymmetricSign")) => crypto::sign(&c),
            (_, Some("asymmetricDecrypt")) => crypto::asymmetric_decrypt(&c),
            (_, Some("macSign")) => crypto::mac_sign(&c),
            (_, Some("macVerify")) => crypto::mac_verify(&c),
            (_, Some("rawEncrypt")) => crypto::raw_encrypt(&c),
            (_, Some("rawDecrypt")) => crypto::raw_decrypt(&c),
            _ => Err("a method without an answer".into()),
        }
    })
}

/// Destroys what became due while the simulator did not run.
pub fn bind(tx: &Transaction<'_>, host: &dyn Host) -> Started<()> {
    material::within(tx, |m| store::settle(&m, host))
        .map_err(|_| "what is due in Cloud KMS could not be done".into())
}
