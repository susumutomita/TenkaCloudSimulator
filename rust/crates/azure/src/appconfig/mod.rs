//! Azure App Configuration: the key-values, labels, locks, revisions and
//! snapshots of the configuration stores in the resource catalog.
mod key_value;
mod list;
mod moment;
mod problem;
mod request;
mod snapshot;
mod store;
#[cfg(test)]
mod tests;
use crate::OWNER;
use crate::dataplane;
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{HeaderValue, Request, Response, header};
use problem::Result;
use request::{Answer, Call, Target};
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_core::{Host, id::random_text};
use tenka_sim_rules::azure::{appconfig::MAX_REQUEST, dataplane::authorize};

const RESOURCE: &str = "Microsoft.AppConfiguration/configurationStores";
const PROVIDER: &str = "/_simulator/providers/azure-appconfig";
/// The one version of the protocol that is served.
const VERSION: &str = "2026-04-01";

type Reply = Response<Vec<u8>>;

/// One operation of the protocol, with the query that it takes besides the
/// version. HEAD is served with GET.
struct Operation {
    id: &'static str,
    method: &'static str,
    path: &'static str,
    query: &'static [&'static str],
    run: fn(&Call<'_>) -> Result<Answer>,
}

const fn operation(
    id: &'static str,
    method: &'static str,
    path: &'static str,
    query: &'static [&'static str],
    run: fn(&Call<'_>) -> Result<Answer>,
) -> Operation {
    Operation {
        id,
        method,
        path,
        query,
        run,
    }
}

#[rustfmt::skip]
static OPERATIONS: &[Operation] = &[
    operation("GetKeys", "GET", "/keys", &["name", "$select", "after"], list::keys),
    operation("GetKeyValues", "GET", "/kv", &["key", "label", "tags", "snapshot", "$select", "after"], list::key_values),
    operation("GetKeyValue", "GET", "/kv/{key}", &["label", "tags", "$select"], key_value::get),
    operation("PutKeyValue", "PUT", "/kv/{key}", &["label"], key_value::put),
    operation("DeleteKeyValue", "DELETE", "/kv/{key}", &["label"], key_value::delete),
    operation("GetLabels", "GET", "/labels", &["name", "$select", "after"], list::labels),
    operation("PutLock", "PUT", "/locks/{key}", &["label"], key_value::lock),
    operation("DeleteLock", "DELETE", "/locks/{key}", &["label"], key_value::unlock),
    operation("GetRevisions", "GET", "/revisions", &["key", "label", "tags", "$select", "after"], list::revisions),
    operation("GetSnapshots", "GET", "/snapshots", &["name", "status", "$select", "after"], snapshot::list),
    operation("GetSnapshot", "GET", "/snapshots/{name}", &["$select"], snapshot::get),
    operation("CreateSnapshot", "PUT", "/snapshots/{name}", &[], snapshot::create),
    operation("UpdateSnapshot", "PATCH", "/snapshots/{name}", &[], snapshot::update),
    operation("GetOperationDetails", "GET", "/operations", &["snapshot"], snapshot::operation),
];

const BOUNDS: &[&str] = &[
    "API version 2026-04-01 only. HMAC signatures, Microsoft Entra tokens and roles are not checked: only the configured local owner may call the stores.",
    "A store must exist in the resource catalog. Deleting it, or its resource group, deletes its content at once; deleted stores are not kept.",
    "1,000 key-values and 100 snapshots in a store, 32 MiB of key-values and snapshots in all stores, 10 KB for a key-value, 1 MB for a snapshot, 100 items on a page.",
    "The history of a store holds the newest 5,000 replaced revisions and 8 MiB, for 7 days in the tiers Free and Developer and for 30 days in the others. The history of all stores holds 32 MiB; the oldest is dropped first.",
    "Snapshots are ready at once. Key Vault references and feature flags are stored and returned as they are, not resolved or evaluated.",
    "A store with publicNetworkAccess Disabled refuses every request to its key-values with 403. A store with disableLocalAuth refuses requests that are signed with an access key with 401. Replicas, customer-managed keys, events, request quotas and access keys do not exist.",
];

pub fn capabilities() -> Value {
    json!({
        "endpoint": format!("{PROVIDER}/{{store}}"), "apiVersion": VERSION,
        "operations": OPERATIONS.iter().map(|o| o.id).collect::<Vec<_>>(), "bounds": BOUNDS
    })
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Reply {
    let mut reply = serve(db, host, subject, request).unwrap_or_else(|p| p.reply());
    if let Ok(Ok(id)) = random_text(host).map(|id| id.parse()) {
        reply.headers_mut().insert("x-ms-request-id", id);
    }
    reply
}

fn serve(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Result<Reply> {
    let access = authorize(&OWNER, Some(subject)).map_err(problem::not_the_owner)?;
    let target = Target::read(request)?;
    let body = request.body();
    access
        .body(None, body, MAX_REQUEST)
        .map_err(|_| problem::LARGE_BODY)?;
    let media = request::header(request, header::CONTENT_TYPE);
    if !body.is_empty() && !media.contains("json") {
        return Err(problem::MEDIA);
    }
    let tx = db.transaction()?;
    let name = std::str::from_utf8(&target.store).unwrap_or_default();
    let (store, document) = dataplane::named(&tx, RESOURCE, name)?.ok_or_else(problem::no_store)?;
    let document: Value = serde_json::from_str(&document)?;
    if dataplane::network(&access, &document).private {
        return Err(problem::FORBIDDEN);
    }
    let authorization = request::header(request, header::AUTHORIZATION);
    let scheme = authorization.split(' ').next().unwrap_or_default();
    if document["properties"]["disableLocalAuth"] == true
        && scheme.eq_ignore_ascii_case("HMAC-SHA256")
    {
        return Err(problem::no_keys());
    }
    let tier = document["sku"]["name"].as_str().unwrap_or_default();
    let run = target.operation.run;
    let call = Call {
        tx: &tx,
        host,
        http: request,
        target,
        store,
        free: ["Free", "Developer"]
            .iter()
            .any(|name| tier.eq_ignore_ascii_case(name)),
        now: host.unix_millis(),
    };
    call.expire()?;
    let answer = run(&call)?;
    let sequence: i64 = tx.query_row(
        "SELECT coalesce(max(seq),0) FROM azure_appconfig_revisions WHERE store=?",
        [&call.store],
        |row| row.get(0),
    )?;
    drop(call);
    tx.commit()?;
    answer.reply(&format!(
        "local={};sn={sequence}",
        STANDARD.encode(sequence.to_string())
    ))
}

impl Answer {
    fn reply(self, sequence: &str) -> Result<Reply> {
        let mut reply = Response::new(Vec::new());
        *reply.status_mut() = self.status;
        let headers = reply.headers_mut();
        headers.insert("sync-token", HeaderValue::from_str(sequence)?);
        if self.body.is_some() {
            let media = format!(
                "application/vnd.microsoft.appconfig.{}+json; charset=utf-8",
                self.kind
            );
            headers.insert(header::CONTENT_TYPE, HeaderValue::from_str(&media)?);
        }
        for (name, value) in self.headers {
            headers.insert(name, HeaderValue::from_str(&value)?);
        }
        if let Some(body) = self.body {
            *reply.body_mut() = (dataplane::encode(&body) + "\n").into_bytes();
        }
        Ok(reply)
    }
}
