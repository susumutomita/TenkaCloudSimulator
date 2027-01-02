//! CloudSearch index field definitions only. No document access or indexing.
use super::*;
use rusqlite::OptionalExtension;

fn options(raw: Option<&str>) -> Result<Option<Value>> {
    raw.map(|value| {
        serde_json::from_str::<Value>(value)
            .ok()
            .filter(Value::is_object)
            .ok_or_else(|| store::Error::Invalid("invalid stored index field").into())
    })
    .transpose()
}

const MAX_FIELDS: usize = 8;

#[derive(Default)]
struct IndexField {
    name: String,
    pending: Option<Value>,
    deployed: Option<Value>,
    deployed_text: Option<String>,
    changed: bool,
    created: i64,
    updated: i64,
    version: i64,
}

fn sequence(db: &rusqlite::Connection, region: &str, domain: &str) -> Result<i64> {
    let seq: i64 = db
        .query_row(
            "SELECT seq FROM aws_catalog_resources WHERE service='cloudsearch'
        AND region=? AND kind='domain' AND parent='' AND name=?",
            [region, domain],
            |row| row.get(0),
        )
        .optional()?
        .ok_or_else(|| {
            attach::fault(
                "notfound",
                "ResourceNotFoundException",
                "The search domain does not exist.",
            )
        })?;
    Ok(seq)
}

// As in cloudSearchLoadFields, validate both copies of every definition
// before filtering or changing any of them. The caller supplies the write
// transaction for a mutation so quota and version checks see the same schema.
fn load_fields(db: &rusqlite::Connection, region: &str, seq: i64) -> Result<Vec<IndexField>> {
    let mut stmt = db.prepare(
        "SELECT name,pending,deployed,created_ms,updated_ms,version FROM aws_cloudsearch_fields
        WHERE region=? AND domain_seq=? ORDER BY name",
    )?;
    let mut rows = stmt.query(rusqlite::params![region, seq])?;
    let mut fields = Vec::new();
    while let Some(row) = rows.next()? {
        if fields.len() >= MAX_FIELDS {
            return Err(store::Error::Invalid("invalid stored field count").into());
        }
        let pending: Option<String> = row.get(1)?;
        let deployed: Option<String> = row.get(2)?;
        fields.push(IndexField {
            name: row.get(0)?,
            pending: options(pending.as_deref())?,
            deployed: options(deployed.as_deref())?,
            changed: pending != deployed,
            deployed_text: deployed,
            created: row.get(3)?,
            updated: row.get(4)?,
            version: row.get(5)?,
        });
    }
    Ok(fields)
}

pub(super) fn describe(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let region = &q.call.region;
    let domain = text(q.input, "DomainName");
    q.auth.authorize(&format!(
        "arn:aws:cloudsearch:{region}:{}:domain/{domain}",
        q.env.account
    ))?;
    let seq = sequence(q.db, region, domain)?;
    let deployed_only = matches!(q.input.get("Deployed"), Some(Raw::Bool(true)));
    let mut fields = Vec::new();
    for field in load_fields(q.db, region, seq)? {
        let IndexField {
            name,
            pending,
            deployed,
            created,
            updated,
            version,
            ..
        } = field;
        let changed = !deployed_only && field.changed;
        if let Some(Raw::Array(names)) = q.input.get("FieldNames")
            && !names.contains(&Raw::String(name))
        {
            continue;
        }
        if deployed_only && deployed.is_none() {
            continue;
        }
        let deleting = changed && pending.is_none();
        let selected = if deployed_only || deleting {
            deployed
        } else {
            pending
        };
        fields.push(json!({
            "Options": selected,
            "Status": {
                "CreationDate": timestamp(created)?,
                "UpdateDate": timestamp(updated)?,
                "UpdateVersion": version,
                "State": if changed {"RequiresIndexDocuments"} else {"Active"},
                "PendingDeletion":deleting
            }
        }));
    }
    attach::reply(q, &json!({"IndexFields":fields}))
}

fn invalid(message: impl Into<String>) -> crate::references::Error {
    Failure::from(crate::raw::Fault::invalid(message)).into()
}

fn definition(fields: &Fields) -> Result<(&str, Option<Value>)> {
    static NAME: std::sync::LazyLock<regex::Regex> =
        std::sync::LazyLock::new(|| regex::Regex::new(r"^[a-z][a-z0-9_]{2,63}$").unwrap());
    let Some(Raw::Object(spec)) = fields.get("IndexField") else {
        let name = text(fields, "IndexFieldName");
        if !NAME.is_match(name) {
            return Err(invalid(
                "IndexFieldName must name a regular text index field; dynamic field names are not supported.",
            ));
        }
        return Ok((name, None));
    };
    let name = text(spec, "IndexFieldName");
    if !NAME.is_match(name) || name == "score" {
        return Err(invalid(
            "IndexFieldName must be 3 to 64 characters, begin with a lowercase letter, use only a-z, 0-9 and _, and not be the reserved name score. Dynamic field names are not supported.",
        ));
    }
    let kind = text(spec, "IndexFieldType");
    if kind != "text" {
        return Err(invalid(format!(
            "Only text index fields are supported; {kind} fields are not."
        )));
    }
    if let Some(key) = spec.keys().find(|k| {
        !matches!(
            k.as_str(),
            "IndexFieldName" | "IndexFieldType" | "TextOptions"
        )
    }) {
        return Err(invalid(format!(
            "Member {key} of IndexField is not supported by the simulator; only TextOptions apply to a text field."
        )));
    }
    let mut enabled = true;
    if let Some(Raw::Object(opts)) = spec.get("TextOptions") {
        if let Some(key) = opts.keys().find(|k| k.as_str() != "ReturnEnabled") {
            return Err(invalid(format!(
                "TextOptions member {key} is not supported by the simulator; only ReturnEnabled is."
            )));
        }
        enabled = !matches!(opts.get("ReturnEnabled"), Some(Raw::Bool(false)));
    }
    Ok((
        name,
        Some(
            json!({"IndexFieldName":name,"IndexFieldType":"text","TextOptions":{"ReturnEnabled":enabled}}),
        ),
    ))
}

pub(super) fn change(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    use crate::{mutation, store::write};
    let region = &q.call.region;
    let domain = text(q.input, "DomainName");
    q.auth.authorize(&format!(
        "arn:aws:cloudsearch:{region}:{}:domain/{domain}",
        q.env.account
    ))?;
    let (name, new) = definition(q.input)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let seq = sequence(&tx, region, domain)?;
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let fields = load_fields(&tx, region, seq)?;
    let count = fields.len();
    let current = fields.into_iter().find(|f| f.name == name);
    let exists = current.is_some();
    let IndexField {
        pending,
        deployed,
        deployed_text,
        created,
        mut updated,
        mut version,
        ..
    } = current.unwrap_or(IndexField {
        created: now,
        updated: now,
        ..Default::default()
    });
    let (shown, changed, deleting) = if let Some(spec) = new {
        if !exists && count >= MAX_FIELDS {
            return Err(attach::fault(
                "limit",
                "LimitExceededException",
                "A domain holds at most 8 index fields in the simulator.",
            )
            .into());
        }
        let encoded = spec.to_string();
        version += 1;
        updated = now;
        write::exactly_one(tx.execute(
 "INSERT INTO aws_cloudsearch_fields(region,domain_seq,name,pending,deployed,created_ms,updated_ms,version)
 VALUES(?,?,?,?,NULL,?,?,1) ON CONFLICT(region,domain_seq,name)
 DO UPDATE SET pending=excluded.pending,updated_ms=excluded.updated_ms,version=version+1",
 rusqlite::params![region,seq,name,encoded,now,now]))?;
        let changed = deployed_text.as_ref() != Some(&encoded);
        (spec, changed, false)
    } else if !exists {
        return Err(attach::fault(
            "notfound",
            "ResourceNotFoundException",
            "The index field does not exist.",
        )
        .into());
    } else if let Some(live) = deployed {
        if pending.is_some() {
            version += 1;
            updated = now;
            write::exactly_one(tx.execute(
                "UPDATE aws_cloudsearch_fields SET pending=NULL,updated_ms=?,version=?
                 WHERE region=? AND domain_seq=? AND name=?",
                rusqlite::params![updated, version, region, seq, name],
            ))?;
        }
        (live, true, true)
    } else {
        write::exactly_one(tx.execute(
            "DELETE FROM aws_cloudsearch_fields WHERE region=? AND domain_seq=? AND name=?",
            rusqlite::params![region, seq, name],
        ))?;
        (pending.ok_or_else(attach::internal)?, false, false)
    };
    let result = attach::reply(
        q,
        &json!({"IndexField":{"Options":shown,"Status":{
        "CreationDate":timestamp(created)?,"UpdateDate":timestamp(updated)?,"UpdateVersion":version,
        "State":if changed{"RequiresIndexDocuments"}else{"Active"},"PendingDeletion":deleting
        }}}),
    )?;
    mutation::commit(q.call.request, tx)?;
    Ok(result)
}

// The catalog owns domain identity and the SQLite delete trigger removes
// index state. Derive the pending flag from the validated domain schema.
pub(super) fn domains(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let mut result = attach::generic(q, input, out)?;
    let Some(Raw::Array(items)) = result.get_mut("DomainStatusList") else {
        return Ok(result);
    };
    let mut query = q.db.prepare(
        "SELECT r.seq, EXISTS(SELECT 1 FROM aws_cloudsearch_indexed i
                  WHERE i.region=r.region AND i.domain_seq=r.seq)
    FROM aws_catalog_resources r
   WHERE r.service='cloudsearch' AND r.region=? AND r.kind='domain' AND r.parent='' AND r.name=?",
    )?;
    for item in items {
        let Raw::Object(fields) = item else {
            return Err(attach::internal().into());
        };
        let state = query
            .query_row([q.call.region.as_str(), text(fields, "DomainName")], |r| {
                Ok((r.get::<_, i64>(0)?, r.get::<_, bool>(1)?))
            })
            .optional()?;
        if let Some((_, true)) = state {
            // No indexed document endpoint is served by this metadata adapter.
            return Err(Failure::from(crate::raw::Fault {
                kind: "unimplemented".into(),
                message: "Indexed CloudSearch domain endpoints are unavailable.".into(),
            })
            .into());
        }
        let pending = match state {
            Some((seq, _)) => load_fields(q.db, &q.call.region, seq)?
                .iter()
                .any(|f| f.changed),
            None => false,
        };
        fields.insert("RequiresIndexDocuments".into(), Raw::Bool(pending));
    }
    Ok(result)
}
