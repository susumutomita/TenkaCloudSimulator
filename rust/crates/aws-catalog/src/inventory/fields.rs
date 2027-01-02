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

pub(super) fn describe(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let region = &q.call.region;
    let domain = text(q.input, "DomainName");
    q.auth.authorize(&format!(
        "arn:aws:cloudsearch:{region}:{}:domain/{domain}",
        q.env.account
    ))?;
    let seq: i64 =
        q.db.query_row(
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
    let deployed_only = matches!(q.input.get("Deployed"), Some(Raw::Bool(true)));
    let mut stmt = q.db.prepare(
        "SELECT name,pending,deployed,created_ms,updated_ms,version FROM aws_cloudsearch_fields
        WHERE region=? AND domain_seq=? ORDER BY name",
    )?;
    let mut rows = stmt.query(rusqlite::params![region, seq])?;
    let mut fields = Vec::new();
    while let Some(row) = rows.next()? {
        let name: String = row.get(0)?;
        let pending: Option<String> = row.get(1)?;
        let deployed: Option<String> = row.get(2)?;
        let changed = !deployed_only && pending != deployed;
        let pending = options(pending.as_deref())?;
        let deployed = options(deployed.as_deref())?;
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
                "CreationDate": timestamp(row.get(3)?)?,
                "UpdateDate": timestamp(row.get(4)?)?,
                "UpdateVersion": row.get::<_,i64>(5)?,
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
    let seq: i64 = tx
        .query_row(
            "SELECT seq FROM aws_catalog_resources WHERE service='cloudsearch'
 AND region=? AND kind='domain' AND parent='' AND name=?",
            [region.as_str(), domain],
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(|| {
            attach::fault(
                "notfound",
                "ResourceNotFoundException",
                "The search domain does not exist.",
            )
        })?;
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let current = tx
        .query_row(
            "SELECT pending,deployed,created_ms,updated_ms,version FROM aws_cloudsearch_fields
 WHERE region=? AND domain_seq=? AND name=?",
            rusqlite::params![region, seq, name],
            |r| {
                Ok((
                    r.get::<_, Option<String>>(0)?,
                    r.get::<_, Option<String>>(1)?,
                    r.get::<_, i64>(2)?,
                    r.get::<_, i64>(3)?,
                    r.get::<_, i64>(4)?,
                ))
            },
        )
        .optional()?;
    let exists = current.is_some();
    let (pending, deployed, created, mut updated, mut version) =
        current.unwrap_or((None, None, now, now, 0));
    let deployed = options(deployed.as_deref())?;
    let pending = options(pending.as_deref())?;
    let (shown, changed, deleting) = if let Some(spec) = new {
        if !exists {
            let count: i64 = tx.query_row(
                "SELECT count(*) FROM aws_cloudsearch_fields WHERE region=? AND domain_seq=?",
                rusqlite::params![region, seq],
                |r| r.get(0),
            )?;
            if count >= 8 {
                return Err(attach::fault(
                    "limit",
                    "LimitExceededException",
                    "A domain holds at most 8 index fields in the simulator.",
                )
                .into());
            }
        }
        version += 1;
        updated = now;
        write::exactly_one(tx.execute(
 "INSERT INTO aws_cloudsearch_fields(region,domain_seq,name,pending,deployed,created_ms,updated_ms,version)
 VALUES(?,?,?,?,NULL,?,?,1) ON CONFLICT(region,domain_seq,name)
 DO UPDATE SET pending=excluded.pending,updated_ms=excluded.updated_ms,version=version+1",
 rusqlite::params![region,seq,name,spec.to_string(),now,now]))?;
        let changed = deployed.as_ref() != Some(&spec);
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
            write::exactly_one(tx.execute("UPDATE aws_cloudsearch_fields SET pending=NULL,updated_ms=?,version=? WHERE region=? AND domain_seq=? AND name=?",rusqlite::params![updated,version,region,seq,name]))?;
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
// index state. Only the pending-field flag needs to be calculated on read.
pub(super) fn domains(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let mut result = attach::generic(q, input, out)?;
    let Some(Raw::Array(items)) = result.get_mut("DomainStatusList") else {
        return Ok(result);
    };
    let mut query = q.db.prepare(
        "SELECT EXISTS(SELECT 1 FROM aws_cloudsearch_indexed i
                  WHERE i.region=r.region AND i.domain_seq=r.seq),
         EXISTS(SELECT 1 FROM aws_cloudsearch_fields f
                  WHERE f.region=r.region AND f.domain_seq=r.seq AND f.pending IS NOT f.deployed)
    FROM aws_catalog_resources r
   WHERE r.service='cloudsearch' AND r.region=? AND r.kind='domain' AND r.parent='' AND r.name=?",
    )?;
    for item in items {
        let Raw::Object(fields) = item else {
            return Err(attach::internal().into());
        };
        let (indexed, pending) = query
            .query_row([q.call.region.as_str(), text(fields, "DomainName")], |r| {
                Ok((r.get::<_, bool>(0)?, r.get::<_, bool>(1)?))
            })
            .optional()?
            .unwrap_or_default();
        if indexed {
            // No indexed document endpoint is served by this metadata adapter.
            return Err(Failure::from(crate::raw::Fault {
                kind: "unimplemented".into(),
                message: "Indexed CloudSearch domain endpoints are unavailable.".into(),
            })
            .into());
        }
        fields.insert("RequiresIndexDocuments".into(), Raw::Bool(pending));
    }
    Ok(result)
}
