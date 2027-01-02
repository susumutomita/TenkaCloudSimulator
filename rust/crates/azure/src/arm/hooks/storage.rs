//! The catalog owns account and service documents. Containers and queues
//! are always read and written through the same transactional stores as HTTP.
use super::Check;
use crate::arm::{Answer, Result, call::Call, fail};
use rusqlite::Transaction;
use serde_json::Value;

#[cfg(not(all(feature = "blob", feature = "queue")))]
mod disabled {
    use super::*;
    pub(in crate::arm::hooks) fn rule(_: &str) -> Option<Check> {
        None
    }

    pub(in crate::arm::hooks) fn serve(call: &Call<'_>, _: &Transaction<'_>) -> Result<Answer> {
        Err(fail(
            501,
            "NotImplemented",
            format!(
                "The simulator runs without the data plane of {}.",
                call.target().full
            ),
        ))
    }

    pub(in crate::arm::hooks) fn created(_: &Call<'_>, _: &Transaction<'_>) -> Result<()> {
        Ok(())
    }

    pub(in crate::arm::hooks) fn released(_: &Transaction<'_>, _: &str, _: &str) -> Result<()> {
        Ok(())
    }

    pub(in crate::arm::hooks) fn endpoints(_: &Call<'_>, _: &mut Value) {}
}
#[cfg(not(all(feature = "blob", feature = "queue")))]
pub(super) use disabled::*;
#[cfg(all(feature = "blob", feature = "queue"))]
pub(super) use enabled::*;
#[cfg(all(feature = "blob", feature = "queue"))]
mod enabled {
    use super::*;
    use crate::arm::hooks::Change;
    use crate::{
        arm::{
            Failure, internal, query_refused, read, refuse,
            spec::Kind,
            store,
            value::{self, any_of, assign, flag, items, present, text},
        },
        blob::accounts::{Account as Blob, Container},
        queue::accounts::Account as Queue,
    };
    use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
    use serde_json::json;
    use time::{OffsetDateTime, format_description::well_known::Rfc3339};

    const ACCOUNT: &str = "storageAccounts";
    const CONTAINERS: &str = "storageAccounts/blobServices/containers";
    const QUEUES: &str = "storageAccounts/queueServices/queues";
    const FEATURE: &str = "the local Blob and Queue services do not have this feature.";
    const NETWORK: &str = "the local Blob and Queue services do not filter callers by network.";

    pub(in crate::arm::hooks) fn rule(name: &str) -> Option<Check> {
        Some(match name {
            ACCOUNT => account_check,
            "storageAccounts/blobServices" => blob_check,
            "storageAccounts/queueServices" => service_check,
            CONTAINERS => |c| container_check(c.document),
            QUEUES => |c| queue_check(c.document),
            _ => return None,
        })
    }

    fn off(doc: &Value, paths: &[&str]) -> Result<()> {
        for path in paths {
            if flag(doc, path, true) {
                return Err(refuse(format!("Member '{path}' cannot be true: {FEATURE}")));
            }
        }
        Ok(())
    }

    fn only(doc: &Value, path: &str, want: &str, reason: &str) -> Result<()> {
        let actual = text(doc, path);
        if !actual.is_empty() && !value::same(actual, want) {
            return Err(refuse(format!("Member '{path}' must be {want}: {reason}")));
        }
        Ok(())
    }

    fn account_check(c: &mut Change<'_>) -> Result<()> {
        let sku = c.text("sku.name");
        if c.text("kind") != "StorageV2" {
            return Err(refuse(
                "Member 'kind' must be StorageV2: general-purpose v1 and Blob Storage accounts are retired, and premium and file accounts are not simulated.",
            ));
        }
        if !any_of(
            sku,
            &[
                "Standard_LRS",
                "Standard_GRS",
                "Standard_RAGRS",
                "Standard_ZRS",
                "Standard_GZRS",
                "Standard_RAGZRS",
            ],
        ) {
            return Err(refuse(
                "Member 'sku.name' must be a Standard SKU of a general-purpose v2 account.",
            ));
        }
        let before = text(c.previous, "sku.name");
        if !before.is_empty() && before.ends_with("ZRS") != sku.ends_with("ZRS") {
            return Err(refuse(format!(
                "A change of the zone redundancy, from '{before}' to '{sku}', needs a conversion, which the simulator does not have."
            )));
        }
        let d = &mut *c.document;
        off(
            d,
            &[
                "properties.isHnsEnabled",
                "properties.isSftpEnabled",
                "properties.isLocalUserEnabled",
                "properties.isNfsV3Enabled",
                "properties.enableExtendedGroups",
            ],
        )?;
        for (path, want, why) in [
            ("properties.publicNetworkAccess", "Enabled", NETWORK),
            ("properties.networkAcls.defaultAction", "Allow", NETWORK),
            (
                "properties.largeFileSharesState",
                "Disabled",
                "file shares are not simulated.",
            ),
            (
                "properties.dnsEndpointType",
                "Standard",
                "the accounts are served only at the addresses in primaryEndpoints.",
            ),
            (
                "properties.encryption.keySource",
                "Microsoft.Storage",
                "customer-managed keys are not simulated.",
            ),
        ] {
            only(d, path, want, why)?
        }
        for rules in [
            "virtualNetworkRules",
            "ipRules",
            "ipv6Rules",
            "resourceAccessRules",
        ] {
            let path = format!("properties.networkAcls.{rules}");
            if !items(d, &path).is_empty() {
                return Err(refuse(format!("Member '{path}' must be empty: {NETWORK}")));
            }
        }
        if present(d, "properties.encryption.keyvaultproperties")
            || present(d, "properties.encryption.identity")
        {
            return Err(refuse(
                "Member 'properties.encryption' cannot name a key: customer-managed keys are not simulated.",
            ));
        }
        assign(d, "sku.tier", "Standard");
        assign(d, "properties.primaryLocation", d["location"].clone());
        Ok(())
    }

    fn service_check(c: &mut Change<'_>) -> Result<()> {
        if !items(c.document, "properties.cors.corsRules").is_empty() {
            return Err(refuse(format!(
                "Member 'properties.cors.corsRules' must be empty: {FEATURE}"
            )));
        }
        Ok(())
    }

    fn blob_check(c: &mut Change<'_>) -> Result<()> {
        service_check(c)?;
        if present(c.document, "properties.defaultServiceVersion") {
            return Err(refuse(
                "Member 'properties.defaultServiceVersion' is not supported: each request must name its version.",
            ));
        }
        off(
            c.document,
            &[
                "properties.isVersioningEnabled",
                "properties.automaticSnapshotPolicyEnabled",
                "properties.deleteRetentionPolicy.enabled",
                "properties.deleteRetentionPolicy.allowPermanentDelete",
                "properties.containerDeleteRetentionPolicy.enabled",
                "properties.changeFeed.enabled",
                "properties.restorePolicy.enabled",
                "properties.lastAccessTimeTrackingPolicy.enable",
                "properties.staticWebsite.enabled",
            ],
        )
    }

    fn container_check(d: &Value) -> Result<()> {
        only(
            d,
            "properties.publicAccess",
            "None",
            "nothing is served anonymously.",
        )
    }

    fn queue_check(d: &Value) -> Result<()> {
        if d["properties"]["metadata"]
            .as_object()
            .is_some_and(|m| !m.is_empty())
        {
            return Err(refuse(
                "Member 'properties.metadata' must be empty: the local Queue service keeps no queue metadata.",
            ));
        }
        Ok(())
    }

    fn error(e: crate::storage::Error) -> Failure {
        if e.status == 500 {
            internal()
        } else {
            fail(e.status, e.code, e.message())
        }
    }

    fn backing(tx: &Transaction<'_>, name: &str) -> Result<()> {
        if !Blob::at(tx, name).exists().map_err(error)? {
            return Err(fail(
                501,
                "NotImplemented",
                "The storage account has no local data plane.",
            ));
        }
        Ok(())
    }

    pub(in crate::arm::hooks) fn created(call: &Call<'_>, tx: &Transaction<'_>) -> Result<()> {
        Blob::at(tx, call.name()).create(call.host).map_err(error)
    }

    pub(in crate::arm::hooks) fn released(
        tx: &Transaction<'_>,
        key: &str,
        below: &str,
    ) -> Result<()> {
        for row in store::rows(
            tx,
            "type='microsoft.storage/storageaccounts' AND (key=? OR key LIKE ? ESCAPE '\\') ORDER BY seq",
            [key, below],
        )? {
            let name = text(&row.document, "name");
            backing(tx, name)?;
            Queue::at(tx, name).delete().map_err(error)?;
            Blob::at(tx, name).delete().map_err(error)?;
        }
        Ok(())
    }

    pub(in crate::arm::hooks) fn endpoints(call: &Call<'_>, document: &mut Value) {
        if call.target().spec.name != ACCOUNT {
            return;
        }
        let name = text(document, "name").to_owned();
        let origin = call.origin();
        for (service, path) in [("blob", "azure"), ("queue", "azure-queue")] {
            assign(
                document,
                &format!("properties.primaryEndpoints.{service}"),
                format!("{origin}/_simulator/providers/{path}/{name}/"),
            );
        }
    }

    fn available(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
        let name = text(&call.body, "name");
        let answer = if !call.target().spec.names(name) {
            json!({"nameAvailable":false,"reason":"AccountNameInvalid","message":format!("The name is not valid for {}.",call.target().full)})
        } else if Blob::at(tx, name).exists().map_err(error)? {
            json!({"nameAvailable":false,"reason":"AlreadyExists","message":format!("The name '{name}' is already taken.")})
        } else {
            json!({"nameAvailable":true})
        };
        Ok((200, Some(answer)))
    }

    pub(in crate::arm::hooks) fn serve(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
        match call.target().spec.name.as_str() {
            CONTAINERS | QUEUES => return kept(call, tx),
            ACCOUNT => {}
            _ => return Err(internal()),
        }
        match call.bound.kind {
            Kind::Available => available(call, tx),
            Kind::Get => {
                let doc = call.read(tx)?.document;
                backing(tx, text(&doc, "name"))?;
                Ok((200, Some(call.observed(tx, doc)?)))
            }
            Kind::List => {
                let answer = call.list(tx)?;
                for row in answer
                    .1
                    .as_ref()
                    .and_then(|p| p["value"].as_array())
                    .ok_or_else(internal)?
                {
                    backing(tx, text(row, "name"))?
                }
                Ok(answer)
            }
            Kind::Put | Kind::Patch | Kind::Delete => {
                if let Some(row) = store::find(tx, &call.key())? {
                    backing(tx, text(&row.document, "name"))?
                }
                match call.bound.kind {
                    Kind::Put => call.put(tx),
                    Kind::Patch => call.patch(tx),
                    _ => call.remove(tx),
                }
            }
            _ => Err(internal()),
        }
    }

    fn container(c: Container) -> Result<Value> {
        let modified = OffsetDateTime::from_unix_timestamp(c.modified)
            .map_err(|_| internal())?
            .format(&Rfc3339)
            .map_err(|_| internal())?;
        Ok(json!({
            "name": c.name, "etag": c.etag,
            "properties": {
                "metadata": c.metadata, "lastModifiedTime": modified,
                "publicAccess": "None", "leaseStatus": "Unlocked",
                "leaseState": "Available", "hasLegalHold": false,
                "hasImmutabilityPolicy": false
            }
        }))
    }

    fn shown(call: &Call<'_>, scope: &str, mut doc: Value) -> Value {
        doc["id"] = json!(format!("{scope}{}", text(&doc, "name")));
        doc["type"] = json!(call.target().full);
        doc
    }

    fn kept(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
        call.scope_exists(tx, call.target().chain().len() - 1)?;
        let parent = store::find(tx, &call.parent_key())?.ok_or_else(internal)?;
        let scope = format!("{}/{}/", text(&parent.document, "id"), call.target().leaf());
        let account = call
            .names
            .first()
            .ok_or_else(internal)?
            .to_ascii_lowercase();
        backing(tx, &account)?;
        if call.bound.kind == Kind::List {
            return list(call, tx, &account, &scope);
        }
        let blobs = Blob::at(tx, &account);
        let queues = Queue::at(tx, &account);
        let name = call.name();
        let is_blob = call.target().spec.name == CONTAINERS;
        let get = || -> Result<Option<Value>> {
            if is_blob {
                blobs
                    .container(name)
                    .map_err(error)?
                    .map(container)
                    .transpose()
            } else {
                Ok(queues.queue(call.host, name).map_err(error)?.map(
                    |q| json!({"name":q.name,"properties":{"approximateMessageCount":q.messages}}),
                ))
            }
        };
        let mut stored = get()?;
        let mut status = 200;
        match call.bound.kind {
            Kind::Delete => {
                if stored.is_some() {
                    if is_blob {
                        blobs.delete_container(name)
                    } else {
                        queues.delete_queue(name)
                    }
                    .map_err(error)?;
                }
                if stored.is_none() || !call.bound.op.responds("200") {
                    status = 204
                }
                return Ok((status, None));
            }
            kind if stored.is_none() && kind != Kind::Put => return Err(call.not_found()),
            Kind::Put | Kind::Patch => {
                let mut body = call.body.clone();
                call.admitted(&body)?;
                call.identity_fields(&mut body)?;
                if stored.is_none() && call.bound.op.responds("201") {
                    status = 201
                }
                if is_blob {
                    container_check(&body)?;
                    let fields = body["properties"]["metadata"].as_object().map(|m| {
                        m.iter()
                            .map(|(k, v)| (k.clone(), v.as_str().unwrap_or_default().to_owned()))
                            .collect()
                    });
                    blobs
                        .put_container(call.host, name, fields.as_ref())
                        .map_err(error)?;
                } else {
                    queue_check(&body)?;
                    queues.put_queue(name).map_err(error)?;
                }
                stored = get()?;
            }
            Kind::Get => {}
            _ => return Err(internal()),
        }
        Ok((
            status,
            Some(call.projected(shown(call, &scope, stored.ok_or_else(internal)?))),
        ))
    }

    // The Go list marker stores the parent path and filter in s and the
    // last returned name in a. Changing the page size preserves the marker.
    #[derive(serde::Serialize, serde::Deserialize)]
    struct Cursor {
        s: String,
        a: String,
    }

    fn list(call: &Call<'_>, tx: &Transaction<'_>, account: &str, scope: &str) -> Result<Answer> {
        let size = match call.params.get("$maxpagesize").and_then(Value::as_str) {
            Some(raw) => raw
                .parse::<i64>()
                .ok()
                .filter(|n| *n > 0)
                .map(|n| n.min(store::LARGEST_PAGE as i64) as usize)
                .ok_or_else(|| {
                    query_refused("Query parameter '$maxpagesize' must be a positive number.")
                })?,
            None => store::PAGE,
        };
        let prefix = call
            .params
            .get("$filter")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let within = format!("{scope}?{prefix}");
        let after = if call.token.is_empty() {
            String::new()
        } else {
            URL_SAFE_NO_PAD
                .decode(&call.token)
                .ok()
                .and_then(|data| serde_json::from_slice::<Cursor>(&data).ok())
                .filter(|c| c.s == within && !c.a.is_empty())
                .ok_or_else(read::bad_token)?
                .a
        };
        let limit = size as i64 + 1;
        let mut rows: Vec<Value> = if call.target().spec.name == CONTAINERS {
            Blob::at(tx, account)
                .containers(prefix, &after, limit)
                .map_err(error)?
                .into_iter()
                .map(container)
                .collect::<Result<_>>()?
        } else {
            Queue::at(tx, account)
                .queues(prefix, &after, limit)
                .map_err(error)?
                .into_iter()
                .map(|name| json!({"name":name,"properties":{}}))
                .collect()
        };
        let op = &call.bound.op;
        let page = op.pageable.as_ref().ok_or_else(internal)?;
        let mut out = json!({});
        if rows.len() > size {
            rows.truncate(size);
            let cursor = Cursor {
                s: within,
                a: text(&rows[size - 1], "name").to_owned(),
            };
            let token =
                URL_SAFE_NO_PAD.encode(serde_json::to_vec(&cursor).map_err(|_| internal())?);
            out[&page.next_link_name] = json!(call.next_link(&token));
        }
        let model = call.target().model();
        let view = model.view(op.responses.get("200").ok_or_else(internal)?);
        let element = view
            .properties
            .get(page.item_name.as_str())
            .and_then(|s| model.resolve(s))
            .and_then(|s| s.items.as_deref())
            .ok_or_else(internal)?;
        out[&page.item_name] = Value::Array(
            rows.into_iter()
                .map(|row| value::project(model, element, shown(call, scope, row), 0))
                .collect(),
        );
        Ok((200, Some(out)))
    }
}
