//! A bounded native subset of the Bigtable Admin API v2 and of the REST mapping
//! of the Bigtable Data API v2. Instances, clusters and app profiles are
//! configuration: no node runs and nothing is replicated. Tables hold real
//! rows. The gRPC protocol of the Data API is not served.
mod admin;
mod data;
mod pattern;
mod store;
#[cfg(test)]
mod tests;
mod wire;

use crate::front::{Result, Values, blank, fault, first, parameters, plain, unserved, wrong};
use crate::rest::{decode, is_json};
use crate::{OWNER, PROJECT};
use http::{HeaderValue, Request, Response};
use rusqlite::{Connection, Transaction};
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::{catalog::zones, rest::quoted};

// The provider-relative paths of the two APIs are named after their hosts.
const ADMIN: &str = "/bigtableadmin/v2/";
const DATA: &str = "/bigtable/v2/";

const ADMIN_BODY: usize = 64 << 10;
const DATA_BODY: usize = 1 << 20;

const BROKEN: &str = "The local Bigtable operation did not complete.";

/// An authorized request to a served method, in its transaction.
struct Call<'a> {
    tx: &'a Transaction<'a>,
    host: &'a dyn Host,
    /// The resource or the parent in the path, without the project.
    name: String,
    query: Values,
    body: &'a [u8],
}

impl Call<'_> {
    fn parameter(&self, name: &str) -> &str {
        first(&self.query, name)
    }
}

/// A served method with the IAM permissions that Google names for it.
struct Method {
    path: &'static str,
    name: &'static str,
    permission: &'static str,
    /// The query parameters that it reads.
    query: &'static [&'static str],
    /// The most bytes of the body; 0 if it has none.
    limit: usize,
    answer: fn(&Call<'_>) -> Result<Value>,
}

const PAGED: &[&str] = &["pageSize", "pageToken"];
// The reference calls pageToken unused and ignored here.
const UNPAGED: &[&str] = &["pageToken"];
const MASKED: &[&str] = &["updateMask"];
const MASKED_WITH_WARNINGS: &[&str] = &["updateMask", "ignoreWarnings"];

macro_rules! methods {
    ($($path:literal $name:literal $permission:literal $query:expr, $limit:expr, $answer:path;)+) => {
        &[$(Method { path: $path, name: $name, permission: $permission, query: $query, limit: $limit, answer: $answer }),+]
    };
}

#[rustfmt::skip]
const METHODS: &[Method] = methods![
    "POST bigtableadmin/v2/projects/*/instances" "projects.instances.create" "bigtable.instances.create, bigtable.clusters.create" &[], ADMIN_BODY, admin::create_instance;
    "GET bigtableadmin/v2/projects/*/instances" "projects.instances.list" "bigtable.instances.list" UNPAGED, 0, admin::list_instances;
    "GET bigtableadmin/v2/projects/*/instances/*" "projects.instances.get" "bigtable.instances.get" &[], 0, admin::get_instance;
    "PATCH bigtableadmin/v2/projects/*/instances/*" "projects.instances.partialUpdateInstance" "bigtable.instances.update" MASKED, ADMIN_BODY, admin::patch_instance;
    "DELETE bigtableadmin/v2/projects/*/instances/*" "projects.instances.delete" "bigtable.instances.delete" &[], 0, admin::delete_instance;
    "POST bigtableadmin/v2/projects/*/instances/*/clusters" "projects.instances.clusters.create" "bigtable.clusters.create" &["clusterId"], ADMIN_BODY, admin::create_cluster;
    "GET bigtableadmin/v2/projects/*/instances/*/clusters" "projects.instances.clusters.list" "bigtable.clusters.list" UNPAGED, 0, admin::list_clusters;
    "GET bigtableadmin/v2/projects/*/instances/*/clusters/*" "projects.instances.clusters.get" "bigtable.clusters.get" &[], 0, admin::get_cluster;
    "PATCH bigtableadmin/v2/projects/*/instances/*/clusters/*" "projects.instances.clusters.partialUpdateCluster" "bigtable.clusters.update" MASKED, ADMIN_BODY, admin::patch_cluster;
    "DELETE bigtableadmin/v2/projects/*/instances/*/clusters/*" "projects.instances.clusters.delete" "bigtable.clusters.delete" &[], 0, admin::delete_cluster;
    "POST bigtableadmin/v2/projects/*/instances/*/appProfiles" "projects.instances.appProfiles.create" "bigtable.appProfiles.create" &["appProfileId", "ignoreWarnings"], ADMIN_BODY, admin::create_app_profile;
    "GET bigtableadmin/v2/projects/*/instances/*/appProfiles" "projects.instances.appProfiles.list" "bigtable.appProfiles.list" PAGED, 0, admin::list_app_profiles;
    "GET bigtableadmin/v2/projects/*/instances/*/appProfiles/*" "projects.instances.appProfiles.get" "bigtable.appProfiles.get" &[], 0, admin::get_app_profile;
    "PATCH bigtableadmin/v2/projects/*/instances/*/appProfiles/*" "projects.instances.appProfiles.patch" "bigtable.appProfiles.update" MASKED_WITH_WARNINGS, ADMIN_BODY, admin::patch_app_profile;
    "DELETE bigtableadmin/v2/projects/*/instances/*/appProfiles/*" "projects.instances.appProfiles.delete" "bigtable.appProfiles.delete" &["ignoreWarnings"], 0, admin::delete_app_profile;
    "POST bigtableadmin/v2/projects/*/instances/*/tables" "projects.instances.tables.create" "bigtable.tables.create" &[], ADMIN_BODY, admin::create_table;
    "GET bigtableadmin/v2/projects/*/instances/*/tables" "projects.instances.tables.list" "bigtable.tables.list" &["pageSize", "pageToken", "view"], 0, admin::list_tables;
    "GET bigtableadmin/v2/projects/*/instances/*/tables/*" "projects.instances.tables.get" "bigtable.tables.get" &["view"], 0, admin::get_table;
    "PATCH bigtableadmin/v2/projects/*/instances/*/tables/*" "projects.instances.tables.patch" "bigtable.tables.update" MASKED_WITH_WARNINGS, ADMIN_BODY, admin::patch_table;
    "DELETE bigtableadmin/v2/projects/*/instances/*/tables/*" "projects.instances.tables.delete" "bigtable.tables.delete" &[], 0, admin::delete_table;
    "POST bigtableadmin/v2/projects/*/instances/*/tables/*:modifyColumnFamilies" "projects.instances.tables.modifyColumnFamilies" "bigtable.tables.update" &[], ADMIN_BODY, admin::modify_column_families;
    "POST bigtableadmin/v2/projects/*/instances/*/tables/*:dropRowRange" "projects.instances.tables.dropRowRange" "bigtable.tables.mutateRows" &[], ADMIN_BODY, admin::drop_row_range;
    "GET bigtableadmin/v2/operations/projects/*/operations" "operations.projects.operations.list" "" PAGED, 0, store::list_operations;
    "GET bigtableadmin/v2/operations/projects/*/instances/*/operations/*" "operations.get" "" &[], 0, store::get_operation;

    "POST bigtable/v2/projects/*/instances/*/tables/*:readRows" "projects.instances.tables.readRows" "bigtable.tables.readRows" &[], DATA_BODY, data::read_rows;
    "GET bigtable/v2/projects/*/instances/*/tables/*:sampleRowKeys" "projects.instances.tables.sampleRowKeys" "bigtable.tables.sampleRowKeys" &["appProfileId"], 0, data::sample_row_keys;
    "POST bigtable/v2/projects/*/instances/*/tables/*:mutateRow" "projects.instances.tables.mutateRow" "bigtable.tables.mutateRows" &[], DATA_BODY, data::mutate_row;
    "POST bigtable/v2/projects/*/instances/*/tables/*:mutateRows" "projects.instances.tables.mutateRows" "bigtable.tables.mutateRows" &[], DATA_BODY, data::mutate_rows;
    "POST bigtable/v2/projects/*/instances/*/tables/*:checkAndMutateRow" "projects.instances.tables.checkAndMutateRow" "bigtable.tables.readRows, bigtable.tables.mutateRows" &[], DATA_BODY, data::check_and_mutate_row;
    "POST bigtable/v2/projects/*/instances/*/tables/*:readModifyWriteRow" "projects.instances.tables.readModifyWriteRow" "bigtable.tables.readRows, bigtable.tables.mutateRows" &[], DATA_BODY, data::read_modify_write_row;
];

pub fn owns(path: &str) -> bool {
    path.starts_with(ADMIN) || path.starts_with(DATA)
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    let endpoint = |prefix: &str| format!("/_simulator/providers/gcp{prefix}");
    let methods = |prefix: &str| {
        let served = METHODS.iter().filter(|m| m.path.contains(&prefix[1..]));
        let mut names: Vec<&str> = served.map(|m| m.name).collect();
        names.sort_unstable();
        names
    };
    Ok(Some(json!({
        "console": true, "project": PROJECT, "zones": zones().collect::<Vec<_>>(),
        "reference": "/_simulator/docs/gcp-bigtable.html",
        "endpoint": endpoint(ADMIN), "methods": methods(ADMIN),
        "dataEndpoint": endpoint(DATA), "dataMethods": methods(DATA),
    })))
}

/// The served method that a request names, its project and the resource below.
fn route(method: &str, path: &str) -> Option<(&'static Method, String, String)> {
    let parts: Vec<&str> = path.strip_prefix('/')?.split('/').collect();
    let (api, mut parts) = parts.split_at_checked(2)?;
    let mut key = format!("{method} {}", api.join("/"));
    if let Some(("operations", rest)) = parts.split_first().map(|(a, b)| (*a, b)) {
        key.push_str("/operations");
        parts = rest;
    }
    let mut names = Vec::with_capacity(parts.len());
    for (i, part) in parts.iter().enumerate() {
        key.push('/');
        if i % 2 == 0 {
            key.push_str(part);
            names.push((*part).to_owned());
            continue;
        }
        let (id, verb) = part.split_once(':').unzip();
        let id = id.unwrap_or(part);
        key.push('*');
        if let Some(verb) = verb {
            key.push(':');
            key.push_str(verb);
        }
        // Other bytes than UTF-8 name nothing here.
        let id = decode(id, false).unwrap_or_else(|| char::REPLACEMENT_CHARACTER.into());
        names.push(Some(id).filter(|id| !id.contains('/'))?);
    }
    let served = METHODS.iter().find(|m| m.path == key)?;
    let project = names.get(1)?.clone();
    let last = names.len() / 2 * 2;
    Some((served, project, names.get(2..last)?.join("/")))
}

fn read_query(raw: &str, known: &[&str]) -> Result<Values> {
    let values = parameters(raw).ok_or_else(|| wrong("Malformed query parameters."))?;
    for (name, given) in &values {
        let common = name == "prettyPrint" || name == "alt" && given[0] == "json";
        if given.len() != 1 || !common && !known.contains(&name.as_str()) {
            return Err(wrong(format!(
                "Query parameter {} is repeated or not supported by this method of the simulator.",
                quoted(name, usize::MAX)
            )));
        }
    }
    Ok(values)
}

fn read_body(request: &Request<Vec<u8>>, limit: usize) -> Result<&[u8]> {
    let (body, most) = (request.body(), limit.max(1 << 10));
    if body.len() > most {
        return Err(wrong(format!(
            "The request body is larger than {} KiB or could not be read.",
            most >> 10
        )));
    }
    if blank(body) {
        return Ok(&[]);
    }
    if limit == 0 {
        return Err(wrong("The request body must be empty."));
    }
    if !is_json(request.headers()) {
        return Err(wrong("The request body must be application/json."));
    }
    Ok(body.trim_ascii())
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let uri = request.uri();
    let Some((method, project, name)) = route(request.method().as_str(), uri.path()) else {
        let why = "The simulator does not serve this Bigtable method.";
        return plain(Err(unserved(why)), BROKEN);
    };
    let answer = || {
        // The owner of the configured project holds every permission of it, any
        // other identity none.
        if subject != OWNER.get() || project != PROJECT.get() {
            let permission = match method.permission {
                "" => "access",
                named => named,
            };
            return Err(fault(
                403,
                "PERMISSION_DENIED",
                format!(
                    "The caller needs {permission} on the project. Only the owner of the local project has its permissions."
                ),
            ));
        }
        let query = read_query(uri.query().unwrap_or_default(), method.query)?;
        let body = read_body(request, method.limit)?;
        let tx = db.transaction()?;
        let answer = (method.answer)(&Call {
            tx: &tx,
            host,
            name,
            query,
            body,
        })?;
        tx.commit()?;
        Ok(answer)
    };
    let mut response = plain(answer(), BROKEN);
    response.headers_mut().insert(
        "x-simulator-gcp-permission",
        HeaderValue::from_static(method.permission),
    );
    response
}
