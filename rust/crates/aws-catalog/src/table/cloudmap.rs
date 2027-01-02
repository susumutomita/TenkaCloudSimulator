//! Cloud Map HTTP namespace metadata. Only namespace changes produce operation
//! records here. Service definitions can be inspected without resolving instances.
use crate::{
    attach::{self, Attachment, Hook, Input},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, Row, read, write},
    value::{Failure, stamp},
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use time::OffsetDateTime;

const MODEL: &str = "servicediscovery";
const DAY_MS: i64 = 86_400_000;
pub(crate) const HOOKS: &[Attachment] = &[
    (
        "servicediscovery.GetNamespace",
        Hook::Handle(attach::generic),
    ),
    (
        "servicediscovery.ListNamespaces",
        Hook::Handle(attach::generic),
    ),
    ("servicediscovery.CreateHttpNamespace", Hook::Handle(change)),
    ("servicediscovery.UpdateHttpNamespace", Hook::Handle(change)),
    ("servicediscovery.DeleteNamespace", Hook::Handle(change)),
    (
        "servicediscovery.GetOperation.handle",
        Hook::Handle(operation),
    ),
    ("servicediscovery.GetService", Hook::Handle(service)),
];

fn invalid(message: &str) -> Failure {
    attach::fault("validation", "InvalidInput", message)
}
fn unsupported() -> Failure {
    attach::fault(
        "unimplemented",
        "",
        "Only local HTTP namespace metadata is supported.",
    )
}
fn missing(kind: &str) -> Failure {
    let code = match kind {
        "operation" => "OperationNotFound",
        "namespace" => "NamespaceNotFound",
        _ => "ServiceNotFound",
    };
    attach::fault(
        "notfound",
        code,
        format!("The requested {kind} does not exist in this region."),
    )
}
fn millis(q: &Lookup) -> i64 {
    q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64
}

fn requested_arn(q: &Lookup, kind: &str) -> Result<String> {
    let id = attach::text(q.input, "Id");
    if id.starts_with("arn:") {
        Ok(id.into())
    } else {
        attach::arn(q, kind, id)
    }
}

fn http_row(q: &Lookup, tx: &Transaction, kind: &str, arn: &str) -> Result<Row> {
    let prefix = attach::arn(q, kind, "")?;
    let id = arn.strip_prefix(&prefix).ok_or_else(|| missing(kind))?;
    let row = match read::find_arn(tx, MODEL, arn) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(missing(kind).into());
        }
        result => result?,
    };
    if row.region != q.call.region || row.kind != kind || row.id != id {
        return Err(missing(kind).into());
    }
    if attach::text(&row.document, "Type") != "HTTP"
        || row.document.contains_key("DnsConfig")
        || row.document.contains_key("HealthCheckConfig")
    {
        return Err(unsupported().into());
    }
    Ok(row)
}

fn service(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &["Id"])?;
    let arn = requested_arn(q, "service")?;
    q.auth.authorize(&arn)?;
    let tx = q.db.unchecked_transaction()?;
    let row = http_row(q, &tx, "service", &arn)?;
    attach::reply(q, &json!({"Service":attach::plain(&row.document)?}))
}

fn operation(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &["OperationId", "OwnerAccount"])?;
    let owner = attach::text(q.input, "OwnerAccount");
    if !owner.is_empty() && owner != q.env.account {
        return Err(invalid("Shared Cloud Map namespaces are unsupported.").into());
    }
    let id = attach::text(q.input, "OperationId");
    let tx = q.db.unchecked_transaction()?;
    let saved = tx
        .query_row(
            "SELECT ns,kind,created,service='',instance='' FROM aws_cloudmap_operations
         WHERE region=? AND id=? AND created>?",
            params![q.call.region, id, millis(q) - DAY_MS],
            |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, i64>(2)?,
                    r.get::<_, bool>(3)?,
                    r.get::<_, bool>(4)?,
                ))
            },
        )
        .optional()?;
    let Some((ns, kind, created, no_service, no_instance)) = saved else {
        q.auth.authorize("*")?;
        return Err(missing("operation").into());
    };
    q.auth.authorize(&attach::arn(q, "namespace", &ns)?)?;
    if !no_service
        || !no_instance
        || !matches!(
            kind.as_str(),
            "CREATE_NAMESPACE" | "UPDATE_NAMESPACE" | "DELETE_NAMESPACE"
        )
    {
        return Err(unsupported().into());
    }
    let at = stamp::format(
        OffsetDateTime::from_unix_timestamp_nanos(i128::from(created) * 1_000_000)
            .map_err(|_| attach::internal())?,
    );
    attach::reply(
        q,
        &json!({"Operation":{
            "Id":id,"Type":kind,"Status":"SUCCESS","OwnerAccount":q.env.account,
            "CreateDate":at,"UpdateDate":at,"Targets":{"NAMESPACE":ns}
        }}),
    )
}

// Operations and receipts share the same budget. Reserve each record inside
// the transaction that changes the namespace, including the second slot on retryable writes.
fn reserve(tx: &Transaction, now: i64) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_cloudmap_operations WHERE created<=?",
        [now - DAY_MS],
    )?;
    tx.execute(
        "DELETE FROM aws_cloudmap_receipts WHERE created<=?",
        [now - DAY_MS],
    )?;
    let n: i64 = tx.query_row(
        "SELECT (SELECT count(*) FROM aws_cloudmap_operations)
        +(SELECT count(*) FROM aws_cloudmap_receipts)",
        [],
        |r| r.get(0),
    )?;
    if n >= 10_000 {
        return Err(attach::fault(
            "limit",
            "ResourceLimitExceeded",
            "The local operation and request receipt budget is full.",
        )
        .into());
    }
    Ok(())
}

fn replay(
    q: &Lookup,
    tx: &Transaction,
    input: &Input,
    scope: &str,
    token: &str,
    fp: &str,
) -> Result<Option<String>> {
    let previous = tx
        .query_row(
            "SELECT fingerprint,result FROM aws_cloudmap_receipts
         WHERE region=? AND action=? AND scope=? AND token=? AND created>?",
            params![q.call.region, q.call.name, scope, token, millis(q) - DAY_MS],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)),
        )
        .optional()?;
    if let Some((stored, result)) = previous {
        if stored != fp {
            return Err(invalid(
                "The creator request ID was already used with different parameters.",
            )
            .into());
        }
        let value: Value = serde_json::from_str(&result).map_err(|_| attach::internal())?;
        let id = value["OperationId"]
            .as_str()
            .filter(|s| !s.is_empty())
            .ok_or_else(attach::internal)?;
        return Ok(Some(id.into()));
    }
    if q.call.name == "CreateHttpNamespace" {
        let legacy = tx
            .query_row(
                "SELECT arn,fingerprint FROM aws_catalog_idempotency
             WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
                params![
                    MODEL,
                    q.call.region,
                    q.call.name,
                    token,
                    q.env.now.unix_timestamp() - 86400
                ],
                |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)),
            )
            .optional()?;
        if let Some((arn, old)) = legacy {
            if old != store::fingerprint(input, &["CreatorRequestId"]).map_err(Failure::from)? {
                return Err(
                    invalid("The namespace creator token has different parameters.").into(),
                );
            }
            let row = http_row(q, tx, "namespace", &arn)?;
            let id = attach::text(&row.document, "OperationId");
            if id.is_empty() {
                return Err(attach::internal().into());
            }
            return Ok(Some(id.into()));
        }
    }
    Ok(None)
}

fn change(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let create = q.call.name == "CreateHttpNamespace";
    let update = q.call.name == "UpdateHttpNamespace";
    let kind = if create {
        attach::only(q, &["Name", "CreatorRequestId", "Description", "Tags"])?;
        if q.input.contains_key("Tags") {
            return Err(unsupported().into());
        }
        "CREATE_NAMESPACE"
    } else if update {
        attach::only(q, &["Id", "Namespace", "UpdaterRequestId"])?;
        "UPDATE_NAMESPACE"
    } else {
        attach::only(q, &["Id"])?;
        "DELETE_NAMESPACE"
    };
    let target = if create {
        "*".into()
    } else {
        requested_arn(q, "namespace")?
    };
    q.auth.authorize(&target)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let region = &q.call.region;
    let current = if create {
        None
    } else {
        Some(http_row(q, &tx, "namespace", &target)?)
    };
    let scope = current
        .as_ref()
        .map(|row| row.id.clone())
        .unwrap_or_default();
    let token = attach::text(
        q.input,
        if create {
            "CreatorRequestId"
        } else {
            "UpdaterRequestId"
        },
    );
    let fp = store::fingerprint(input, &[]).map_err(Failure::from)?;
    if !token.is_empty()
        && let Some(id) = replay(q, &tx, input, &scope, token, &fp)?
    {
        let reply = attach::reply(q, &json!({"OperationId":id}))?;
        mutation::commit(q.call.request, tx)?;
        return Ok(reply);
    }
    let now = millis(q);
    let op = attach::issue(q, "uuid")?;
    let ns = if let Some(mut row) = current {
        if update {
            let Some(Raw::Object(patch)) = q.input.get("Namespace") else {
                return Err(invalid("Namespace is required.").into());
            };
            if patch.keys().any(|key| key != "Description") {
                return Err(unsupported().into());
            }
            if let Some(desc) = patch.get("Description") {
                row.document.insert("Description".into(), desc.clone());
            }
            write::update_row(&tx, &row)?;
        } else {
            if read::count_kind(&tx, MODEL, region, "service", &row.id)? > 0 {
                return Err(attach::fault(
                    "dependents",
                    "ResourceInUse",
                    "Delete services before deleting the namespace.",
                )
                .into());
            }
            write::delete_row(&tx, &row)?;
        }
        row.id
    } else {
        let name = attach::text(q.input, "Name");
        if read::name_taken(&tx, MODEL, region, "namespace", "", name)? {
            return Err(attach::fault(
                "conflict",
                "NamespaceAlreadyExists",
                "This namespace already exists.",
            )
            .into());
        }
        let res = attach::resource(q, "namespace")?;
        if read::count_kind(&tx, MODEL, region, "namespace", "")? >= crate::admit::live_limit(res) {
            return Err(attach::fault(
                "limit",
                "ResourceLimitExceeded",
                "The local resource limit for this scope was reached.",
            )
            .into());
        }
        let id = attach::issue(q, "alnum:16:ns-")?;
        let arn = attach::arn(q, "namespace", &id)?;
        let mut document = attach::document(&json!({
            "Id":id,"Arn":arn,"Name":name,"Type":"HTTP","ResourceOwner":q.env.account,
            "CreateDate":stamp::format(q.env.now),"OperationId":op,"ServiceCount":0,
            "Properties":{"HttpProperties":{"HttpName":name}}
        }))?;
        for key in ["CreatorRequestId", "Description"] {
            if let Some(value) = q.input.get(key) {
                document.insert(key.into(), value.clone());
            }
        }
        write::insert_row(
            &tx,
            &Row {
                service: MODEL.into(),
                region: region.clone(),
                kind: "namespace".into(),
                id: id.clone(),
                name: name.into(),
                arn,
                document,
                seq: write::next_seq(&tx)?,
                ..Default::default()
            },
        )?;
        id
    };
    reserve(&tx, now)?;
    write::exactly_one(tx.execute(
        "INSERT INTO aws_cloudmap_operations(region,id,ns,service,instance,kind,created)
         VALUES(?,?,?,'','',?,?)",
        params![region, op, ns, kind, now],
    ))?;
    let result = json!({"OperationId":op});
    if !token.is_empty() {
        reserve(&tx, now)?;
        write::exactly_one(tx.execute(
            "INSERT INTO aws_cloudmap_receipts(region,action,scope,token,fingerprint,result,created)
             VALUES(?,?,?,?,?,?,?)",
            params![region, q.call.name, scope, token, fp, result.to_string(), now],
        ))?;
    }
    let reply = attach::reply(q, &result)?;
    mutation::commit(q.call.request, tx)?;
    Ok(reply)
}
