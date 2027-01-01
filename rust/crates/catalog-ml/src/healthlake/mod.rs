//! Amazon HealthLake: FHIR data stores, their FHIR R4 endpoint and their
//! import and export jobs, for synthetic records only.
use http::StatusCode;
use rusqlite::Connection;
use serde_json::{Map, Value};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, Input, generic, internal, refuse},
    dispatch::Fields,
    lookup::{Lookup, lookup_path},
    project::Projection,
    raw::{Raw, normalize},
    references::Result,
    store::{self as rows, Row, read},
    traffic::origin,
    value::Failure,
};
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) mod fhir;
mod jobs;
mod moment;
mod page;
mod resource;
mod search;
mod store;
mod types;
use resource::text;

const MODEL: &str = "healthlake";
const INVALID: &str = "ValidationException";
/// How long a new data store stays CREATING. AWS gives no duration.
const ACTIVE_AFTER: Duration = Duration::SECOND;

pub(crate) const HOOKS: &[Attachment] = &[
    ("healthlake.Resources.datastore.at", Hook::At(at)),
    ("healthlake.CreateFHIRDatastore.check", Hook::Check(create)),
    (
        "healthlake.CreateFHIRDatastore.handle",
        Hook::Handle(datastores),
    ),
    (
        "healthlake.DescribeFHIRDatastore.handle",
        Hook::Handle(datastores),
    ),
    ("healthlake.ListFHIRDatastores.check", Hook::Check(list)),
    (
        "healthlake.ListFHIRDatastores.handle",
        Hook::Handle(datastores),
    ),
    (
        "healthlake.DeleteFHIRDatastore.handle",
        Hook::Handle(datastores),
    ),
    (
        "healthlake.StartFHIRImportJob.check",
        Hook::Check(jobs::check),
    ),
    (
        "healthlake.StartFHIRImportJob.record",
        Hook::Stored(jobs::import),
    ),
    (
        "healthlake.ListFHIRImportJobs.keep",
        Hook::Keep(jobs::submitted),
    ),
    (
        "healthlake.StartFHIRExportJob.check",
        Hook::Check(jobs::check),
    ),
    (
        "healthlake.StartFHIRExportJob.record",
        Hook::Stored(jobs::export),
    ),
    (
        "healthlake.ListFHIRExportJobs.keep",
        Hook::Keep(jobs::submitted),
    ),
];

/// A refusal of the FHIR endpoint: a status and the one issue of its
/// OperationOutcome.
#[derive(Debug)]
struct Refusal {
    status: StatusCode,
    code: &'static str,
    message: String,
}
impl Refusal {
    fn new(status: StatusCode, code: &'static str, message: impl Into<String>) -> Self {
        Self {
            status,
            code,
            message: message.into(),
        }
    }

    fn outcome(&self) -> Raw {
        let text = |text: &str| Raw::String(text.into());
        let object = |members: Vec<(&str, Raw)>| {
            let members = members
                .into_iter()
                .map(|(name, value)| (name.into(), value));
            Raw::Object(members.collect())
        };
        let issue = object(vec![
            ("severity", text("error")),
            ("code", text(self.code)),
            ("diagnostics", text(&self.message)),
        ]);
        object(vec![
            ("resourceType", text("OperationOutcome")),
            ("issue", Raw::Array(vec![issue])),
        ])
    }
}
fn invalid(code: &'static str, message: impl Into<String>) -> Refusal {
    Refusal::new(StatusCode::BAD_REQUEST, code, message)
}

/// Why a resource was not stored or read.
enum Fail {
    Refused(Refusal),
    /// The data store keeps no other id.
    Full,
    Failure(Failure),
}
impl From<Refusal> for Fail {
    fn from(refusal: Refusal) -> Self {
        Self::Refused(refusal)
    }
}
impl From<Failure> for Fail {
    fn from(failure: Failure) -> Self {
        Self::Failure(failure)
    }
}
impl From<rusqlite::Error> for Fail {
    fn from(_: rusqlite::Error) -> Self {
        Self::Failure(internal())
    }
}

/// A data store is ACTIVE once its creation time has passed, also one that an
/// earlier version stored as CREATING.
fn at(document: &mut Fields, now: OffsetDateTime) {
    let created = OffsetDateTime::parse(text(document.get("CreatedAt")), &Rfc3339);
    if text(document.get("DatastoreStatus")) == "CREATING"
        && created.is_ok_and(|created| now >= created + ACTIVE_AFTER)
    {
        document.insert("DatastoreStatus".into(), Raw::String("ACTIVE".into()));
    }
}

/// The data store, when it can take FHIR requests and jobs. It is read in the
/// transaction that uses it.
fn active(db: &Connection, arn: &str, now: OffsetDateTime) -> std::result::Result<Row, Fail> {
    let mut store = match read::find_arn(db, MODEL, arn) {
        Ok(store) => store,
        Err(rows::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(Refusal::new(
                StatusCode::NOT_FOUND,
                "not-found",
                "The data store does not exist.",
            )
            .into());
        }
        Err(_) => return Err(internal().into()),
    };
    at(&mut store.document, now);
    match text(store.document.get("DatastoreStatus")) {
        "ACTIVE" => Ok(store),
        status => Err(Refusal::new(
            StatusCode::CONFLICT,
            "conflict",
            format!("The data store is {status}, not ACTIVE."),
        )
        .into()),
    }
}

/// Add the address of the local FHIR endpoint to the declared operations. A
/// request that did not arrive on a numeric loopback socket has no address to
/// report.
fn datastores(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let mut reply = generic(q, input, out)?;
    let Some(origin) = origin(q.call.request) else {
        return Ok(reply);
    };
    let locate = |store: &mut Fields| {
        if let Some(Raw::String(id)) = store.get("DatastoreId") {
            let endpoint = format!("{origin}/datastore/{id}/r4/");
            store.insert("DatastoreEndpoint".into(), Raw::String(endpoint));
        }
    };
    if let Some(Raw::Array(stores)) = reply.get_mut("DatastorePropertiesList") {
        for store in stores {
            if let Raw::Object(store) = store {
                locate(store);
            }
        }
        return Ok(reply);
    }
    if let Some(Raw::Object(store)) = reply.get_mut("DatastoreProperties") {
        locate(store);
    }
    locate(&mut reply);
    Ok(reply)
}

/// The documented rules of the creation of a data store.
fn create(input: &mut Fields) -> Checked {
    let refused = |message: &str| Err(refuse(INVALID, message));
    if input.contains_key("PreloadDataConfig") {
        return refused(
            "PreloadDataConfig is not supported: the Synthea sample data is AWS-owned data.",
        );
    }
    if input.contains_key("SseConfiguration") {
        let given = |member: &str| {
            lookup_path(
                input,
                &format!("SseConfiguration.KmsEncryptionConfig.{member}"),
            )
        };
        let keyed = given("KmsKeyId").is_some();
        let managed = text(given("CmkType")) == "CUSTOMER_MANAGED_KMS_KEY";
        if managed && !keyed {
            return refused("A customer managed key needs its KmsKeyId.");
        }
        if !managed && keyed {
            return refused("KmsKeyId applies only to the CUSTOMER_MANAGED_KMS_KEY type.");
        }
    }
    let Some(Raw::Object(provider)) = input.get("IdentityProviderConfiguration") else {
        return Ok(());
    };
    if text(provider.get("AuthorizationStrategy")) == "AWS_AUTH" {
        let grained = provider.get("FineGrainedAuthorizationEnabled") == Some(&Raw::Bool(true));
        if grained || provider.contains_key("Metadata") || provider.contains_key("IdpLambdaArn") {
            return refused(
                "The AWS_AUTH strategy takes no metadata, Lambda function or fine-grained authorization.",
            );
        }
        return Ok(());
    }
    match provider.get("Metadata") {
        Some(Raw::String(metadata)) => smart(metadata).or_else(refused),
        _ => Ok(()),
    }
}

/// The metadata of a SMART on FHIR provider.
fn smart(metadata: &str) -> std::result::Result<(), &'static str> {
    let metadata =
        serde_json::from_slice::<Option<Map<String, Value>>>(&normalize(metadata.as_bytes()))
            .map_err(|_| "Metadata must be a JSON object.")?
            .unwrap_or_default();
    let items = |value: &Value| value.as_array().cloned().unwrap_or_default();
    if let Some(grants) = metadata.get("grant_types_supported").map(items) {
        if grants.is_empty() {
            return Err("grant_types_supported needs at least one grant type.");
        }
        if !grants
            .iter()
            .all(|grant| grant == "authorization_code" || grant == "client_credentials")
        {
            return Err("grant_types_supported accepts authorization_code and client_credentials.");
        }
    }
    if let Some(methods) = metadata.get("code_challenge_methods_supported").map(items)
        && !methods.contains(&"S256".into())
    {
        return Err("code_challenge_methods_supported must include S256.");
    }
    Ok(())
}

/// Flatten the equality members of Filter onto the stored members that they
/// compare, and refuse the bounds of the creation time.
fn list(input: &mut Fields) -> Checked {
    let Some(Raw::Object(mut filter)) = input.remove("Filter") else {
        return Ok(());
    };
    for member in ["CreatedBefore", "CreatedAfter"] {
        if filter.contains_key(member) {
            return Err(refuse(
                INVALID,
                format!("Filter {member} is not supported by the simulator."),
            ));
        }
    }
    let equal = BTreeMap::from_iter(
        ["DatastoreName", "DatastoreStatus"]
            .into_iter()
            .filter_map(|member| Some((member.to_owned(), filter.remove(member)?))),
    );
    input.extend(equal);
    Ok(())
}
