//! Amazon Q Business applications, indexes and retrievers, text documents
//! from requests and S3 data sources, the search of their passages, and
//! answers from the operator's local model. No conversation is stored.
use rusqlite::{Connection, Transaction};
use sha2::{Digest, Sha256};
use std::fmt::Write;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, Input, RoleRead, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    raw::Raw,
    references::{Error, Result},
    store::{self, Row, read},
    value::{Canonical, Failure},
};
use time::OffsetDateTime;
mod attributes;
mod chat;
mod documents;
mod metadata;
mod search;
mod settings;
mod sources;
mod words;
pub use chat::MAPPING;
use settings::Settings;

const MODEL: &str = "qbusiness";

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "qbusiness.CreateApplication.check",
        Hook::Check(application_members),
    ),
    (
        "qbusiness.GetApplication.handle",
        Hook::Handle(documents::get_application),
    ),
    (
        "qbusiness.DeleteApplication.record",
        Hook::Stored(delete_sources),
    ),
    (
        "qbusiness.GetIndex.handle",
        Hook::Handle(documents::get_index),
    ),
    ("qbusiness.CreateRetriever.check", Hook::Check(retriever)),
    (
        "qbusiness.UpdateRetriever.merged",
        Hook::Merged(changed_retriever),
    ),
    ("qbusiness.CreateDataSource.check", Hook::Check(new_source)),
    (
        "qbusiness.CreateDataSource.record",
        Hook::Stored(keep_application),
    ),
    ("qbusiness.UpdateDataSource.check", Hook::Check(source)),
    (
        "qbusiness.StartDataSourceSyncJob.handle",
        Hook::Handle(sources::start),
    ),
    (
        "qbusiness.ListDataSourceSyncJobs.handle",
        Hook::Handle(sources::list),
    ),
    (
        "qbusiness.BatchPutDocument.handle",
        Hook::Handle(documents::put),
    ),
    (
        "qbusiness.BatchDeleteDocument.handle",
        Hook::Handle(documents::delete),
    ),
    (
        "qbusiness.ListDocuments.handle",
        Hook::Handle(documents::list),
    ),
    (
        "qbusiness.SearchRelevantContent.handle",
        Hook::Handle(search::search),
    ),
    ("qbusiness.ChatSync.handle", Hook::Handle(chat::chat)),
    (
        "qbusiness.Resources.application.projectResponse",
        Hook::Document(settle),
    ),
    (
        "qbusiness.Resources.index.projectResponse",
        Hook::Document(settle),
    ),
];

fn refuse(message: impl Into<String>) -> Failure {
    fault("validation", "ValidationException", message)
}

fn application_members(input: &mut Fields) -> Checked {
    for member in [
        "identityCenterInstanceArn",
        "iamIdentityProviderArn",
        "clientIdsForOIDC",
        "quickSightConfiguration",
    ] {
        if input.contains_key(member) {
            return Err(refuse(format!(
                "{member} is not supported: only ANONYMOUS applications are served."
            )));
        }
    }
    if text(input, "identityType") != "ANONYMOUS" {
        return Err(refuse(
            "identityType must be ANONYMOUS: no identity provider exists in the simulator.",
        ));
    }
    Ok(())
}

fn retriever(input: &mut Fields) -> Checked {
    let kind = text(input, "type");
    let want = match kind {
        "NATIVE_INDEX" => "nativeIndexConfiguration",
        "KENDRA_INDEX" => "kendraIndexConfiguration",
        _ => "",
    };
    if let Some(Raw::Object(configuration)) = input.get("configuration")
        && configuration.contains_key(want)
    {
        return Ok(());
    }
    Err(refuse(format!(
        "The retriever configuration must hold {want} for type {kind}."
    )))
}

fn changed_retriever(document: &mut Fields, supplied: &Fields) -> Checked {
    if supplied.contains_key("configuration") {
        return retriever(document);
    }
    Ok(())
}

/// The members of a data source that the official shape leaves open.
fn source(input: &mut Fields) -> Checked {
    if input.contains_key("roleArn") && text(input, "roleArn").is_empty() {
        return Err(refuse("roleArn must name the role that reads the bucket."));
    }
    for member in [
        "vpcConfiguration",
        "documentEnrichmentConfiguration",
        "mediaExtractionConfiguration",
    ] {
        if input.contains_key(member) {
            return Err(refuse(format!(
                "{member} is not supported: a sync job reads the local S3 store and indexes text as given."
            )));
        }
    }
    if !text(input, "syncSchedule").is_empty() {
        return Err(refuse(
            "syncSchedule is not supported: a sync job runs only when StartDataSourceSyncJob is called.",
        ));
    }
    if let Some(configuration) = input.get("configuration") {
        Settings::read(configuration)?;
    }
    Ok(())
}

fn new_source(input: &mut Fields) -> Checked {
    if !input.contains_key("roleArn") {
        return Err(refuse(
            "roleArn is required: an S3 data source reads the bucket with this role.",
        ));
    }
    source(input)
}

/// Keep the application of a data source, which GetDataSource returns.
fn keep_application(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Transaction<'_>,
    source: &mut Row,
) -> Result<()> {
    let app = Raw::String(text(q.input, "applicationId").into());
    source.document.insert("applicationId".into(), app);
    Ok(())
}

/// Delete the data sources of an application's indexes. The cascade of the
/// catalog removes only direct children.
fn delete_sources(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    application: &mut Row,
) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_catalog_resources WHERE service='qbusiness' AND kind='dataSource' AND substr(arn,1,length(?1))=?1",
        [format!("{}/", application.arn)],
    )
    .map_err(database)?;
    Ok(())
}

/// Nothing is provisioned, so a row that an earlier release stored as being
/// created is active.
fn settle(document: &mut Fields) {
    if text(document, "status") == "CREATING" {
        document.insert("status".into(), Raw::String("ACTIVE".into()));
    }
}

fn database(error: rusqlite::Error) -> Error {
    store::Error::from(error).into()
}

fn application(q: &Lookup<'_, '_, '_, '_>, id: &str) -> String {
    format!(
        "arn:aws:qbusiness:{}:{}:application/{id}",
        q.call.region, q.env.account
    )
}

fn index(q: &Lookup<'_, '_, '_, '_>, app: &str, id: &str) -> String {
    format!("{}/index/{id}", application(q, app))
}

/// Ask IAM about the application and then about the index, before anything is
/// read, and return the ARN of the index.
fn authorize_index(q: &mut Lookup<'_, '_, '_, '_>, app: &str, id: &str) -> Result<String> {
    let parent = application(q, app);
    q.auth.authorize(&parent)?;
    let arn = index(q, app, id);
    q.auth.authorize(&arn)?;
    Ok(arn)
}

/// The members that the errors about one resource require.
fn names(kind: &str, id: &str) -> Fields {
    Fields::from([
        ("resourceId".into(), Raw::String(id.into())),
        ("resourceType".into(), Raw::String(kind.into())),
    ])
}

/// An index or a retriever of an application, or a data source of an index.
fn child(db: &Connection, region: &str, kind: &str, parent: &str, id: &str) -> Result<Row> {
    match read::find_identity(db, MODEL, region, kind, parent, id) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            let mut missing = fault(
                "notfound",
                "",
                format!("The {kind} {id} does not exist under {parent} in this Region."),
            );
            missing.fields = names(kind, id);
            Err(missing.into())
        }
        found => Ok(found?),
    }
}

/// How this service reads the objects that a role may read.
fn reader<'a>(q: &'a Lookup<'_, '_, '_, '_>) -> RoleRead<'a> {
    RoleRead {
        service: "qbusiness.amazonaws.com",
        noun: "role",
        region: &q.call.region,
        ..RoleRead::default()
    }
}

fn millis(time: OffsetDateTime) -> i64 {
    i64::try_from(time.unix_timestamp_nanos().div_euclid(1_000_000)).unwrap_or(i64::MAX)
}

fn page_size(input: &Input, fallback: i64) -> i64 {
    match input.get("maxResults") {
        Some(Canonical::Integer(size)) => *size,
        _ => fallback,
    }
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().fold(String::new(), |mut out, byte| {
        let _ = write!(out, "{byte:02x}");
        out
    })
}

/// A page token names the last place of its page and belongs to one list.
fn token(list: &str, place: i64) -> String {
    let digest = Sha256::digest(format!("qbusiness-documents:{list}"));
    format!("{place}.{}", hex(&digest[..8]))
}

fn place(given: &str, list: &str) -> Option<i64> {
    let place = given.split('.').next()?.parse().ok()?;
    (given == token(list, place)).then_some(place)
}
