//! Private, unpublished DataZone definitions in an explicitly owned project.
use super::*;
use rusqlite::{OptionalExtension, Transaction, params};
use store::{read, write};
pub(crate) const HOOKS: &[Attachment] = &[
    ("datazone.CreateAssetType.handle", Hook::Handle(handle)),
    ("datazone.GetAssetType.handle", Hook::Handle(handle)),
    ("datazone.DeleteAssetType.handle", Hook::Handle(handle)),
    ("datazone.CreateAsset.handle", Hook::Handle(handle)),
    ("datazone.GetAsset.handle", Hook::Handle(handle)),
    ("datazone.CreateAssetRevision.handle", Hook::Handle(handle)),
    ("datazone.ListAssetRevisions.handle", Hook::Handle(handle)),
    ("datazone.DeleteAsset.handle", Hook::Handle(handle)),
];

fn invalid(s: impl Into<String>) -> Failure {
    attach::fault("validation", "ValidationException", s)
}

fn missing(s: impl Into<String>) -> Failure {
    attach::fault("notfound", "ResourceNotFoundException", s)
}

fn conflict(s: impl Into<String>) -> Failure {
    attach::fault("conflict", "ConflictException", s)
}

fn quota(s: &str) -> Failure {
    attach::fault("limit", "ServiceQuotaExceededException", s)
}

fn unsupported() -> Failure {
    attach::fault(
        "unimplemented",
        "",
        "Only private definitions with explicit project ownership and complete results without tokens are supported.",
    )
}

fn identifier(key: &str, s: &str) -> attach::Checked {
    if s.is_empty()
        || s.starts_with('.')
        || s.ends_with('.')
        || !s
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'.')
    {
        return Err(invalid(format!(
            "{key} {s:?} does not match the asset type identifier pattern."
        )));
    }
    Ok(())
}

fn validate(op: &str, f: &Fields) -> attach::Checked {
    if f.contains_key("clientToken") || f.contains_key("nextToken") {
        return Err(unsupported());
    }
    if !op.starts_with("Create") {
        return Ok(());
    }
    if op == "CreateAssetType" {
        let name = text(f, "name");
        if name.is_empty() || !name.bytes().all(|c| c.is_ascii_alphanumeric() || c == b'_') {
            return Err(invalid(
                "Asset type names are letters, digits and underscores in the simulator.",
            ));
        }
    } else {
        if op == "CreateAsset" {
            let ty = text(f, "typeIdentifier");
            identifier("typeIdentifier", ty)?;
            if ty.contains('.') {
                return Err(invalid(format!(
                    "Only custom asset types are supported by the simulator; {ty} is not one."
                )));
            }
        }
        for k in [
            "glossaryTerms",
            "predictionConfiguration",
            "externalIdentifier",
        ] {
            if f.contains_key(k) {
                return Err(invalid(format!("{k} is not supported by the simulator.")));
            }
        }
    }
    for key in ["name", "description"] {
        if text(f, key).chars().any(char::is_control) {
            return Err(invalid(format!(
                "{key} must not contain control characters."
            )));
        }
    }
    if f.contains_key("typeRevision") && text(f, "typeRevision") != "1" {
        return Err(missing(
            "Custom asset types have only revision 1 in the simulator.",
        ));
    }
    if matches!(f.get("formsInput"),Some(Raw::Object(v)) if !v.is_empty())
        || matches!(f.get("formsInput"),Some(Raw::Array(v)) if !v.is_empty())
    {
        return Err(invalid(
            "formsInput must be empty: form types are not supported by the simulator.",
        ));
    }
    Ok(())
}

fn parent(
    q: &Lookup,
    tx: &Transaction,
    domain: Option<&store::Row>,
    id: &str,
) -> Result<store::Row> {
    let (kind, scope, arn, msg) = if let Some(d) = domain {
        (
            "project",
            d.id.as_str(),
            format!("{}/project/{id}", d.arn),
            format!("Project {id} does not exist in domain {}.", d.id),
        )
    } else {
        (
            "domain",
            "",
            format!(
                "arn:aws:datazone:{}:{}:domain/{id}",
                q.call.region, q.env.account
            ),
            format!("Domain {id} does not exist."),
        )
    };
    match read::find_by(tx, "datazone", &q.call.region, kind, scope, id, "id") {
        Ok(row) if row.arn == arn => {
            if domain.is_some() {
                let owner = text(&row.document, "createdBy");
                if matches!(owner, "" | "simulator") {
                    return Err(unsupported().into());
                }
                if owner != q.call.principal {
                    return Err(attach::fault(
                        "denied",
                        "AccessDeniedException",
                        format!("The caller is not a member of project {id}."),
                    )
                    .into());
                }
            }
            Ok(row)
        }
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(if q.call.name == "CreateAssetType" {
                invalid(msg)
            } else {
                missing(msg)
            }
            .into())
        }
        Err(e) => Err(e.into()),
    }
}

fn project(q: &Lookup, tx: &Transaction, d: &store::Row, arn: &str) -> Result<store::Row> {
    let id = arn
        .strip_prefix(&format!("{}/project/", d.arn))
        .ok_or_else(unsupported)?;
    parent(q, tx, Some(d), id)
}

fn handle(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    validate(q.call.name, q.input)?;
    q.auth.authorize("*")?;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let domain = parent(q, &tx, None, text(q.input, "domainIdentifier"))?;
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let value = if q.call.name.ends_with("AssetType") {
        asset_type(q, &tx, &domain, now)?
    } else {
        asset(q, input, &tx, &domain, now)?
    };
    let out = attach::reply(q, &value)?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(out)
}

fn asset_type(q: &Lookup, tx: &Transaction, d: &store::Row, now: i64) -> Result<Value> {
    let domain = &d.arn;
    let name = if q.call.name == "CreateAssetType" {
        let name = text(q.input, "name");
        let p = parent(q, tx, Some(d), text(q.input, "owningProjectIdentifier"))?;
        let (exists, count): (bool, i64) = tx.query_row(
            "SELECT count(*) FILTER(WHERE name=?),count(*)
              FROM aws_datazone_asset_types
              WHERE domain=?",
            params![name, domain],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if exists {
            return Err(conflict(format!(
                "Asset type {name} already exists in domain {}.",
                d.id
            ))
            .into());
        }
        if count >= 64 {
            return Err(quota("A domain holds at most 64 asset types in the simulator.").into());
        }
        write::exactly_one(tx.execute(
"INSERT INTO aws_datazone_asset_types(domain,name,project,description,created_ms,created_by,seq)
  VALUES(?,?,?,?,?,?,?)",
params![domain,name,p.arn,text(q.input,"description"),now,q.call.principal,write::next_seq(tx)?]))?;
        name
    } else {
        let id = text(q.input, "identifier");
        identifier("identifier", id)?;
        id
    };
    let (owner, desc, ms, by): (String, String, i64, String) = tx
        .query_row(
            "SELECT project,description,created_ms,created_by
              FROM aws_datazone_asset_types
              WHERE domain=? AND name=?",
            params![domain, name],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?)),
        )
        .optional()?
        .ok_or_else(|| {
            missing(format!(
                "Asset type {name} does not exist in domain {}.",
                d.id
            ))
        })?;
    let p = project(q, tx, d, &owner)?;
    if q.call.name == "DeleteAssetType" {
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM aws_datazone_assets WHERE domain=? AND type_name=?",
            params![domain, name],
            |r| r.get(0),
        )?;
        if count > 0 {
            return Err(conflict(format!("Asset type {name} is used by {count} assets.")).into());
        }
        write::exactly_one(tx.execute(
            "DELETE FROM aws_datazone_asset_types WHERE domain=? AND name=? AND project=?",
            params![domain, name, owner],
        ))?;
        return Ok(json!({}));
    }
    if let Some(Raw::String(v)) = q.input.get("revision")
        && v != "1"
    {
        return Err(missing(format!("Asset type {name} has no revision {v}.")).into());
    }
    let mut view = json!({
        "domainId":d.id,
        "name": name,
        "revision": "1",
        "formsOutput": {},
        "owningProjectId": p.id,
        "createdAt": timestamp(ms)?,
        "createdBy": by
    });
    if !desc.is_empty() {
        view["description"] = json!(desc)
    }
    Ok(view)
}

fn create(q: &mut Lookup, tx: &Transaction, d: &store::Row) -> Result<String> {
    let p = parent(q, tx, Some(d), text(q.input, "owningProjectIdentifier"))?;
    let ty = text(q.input, "typeIdentifier").to_owned();
    let owner: String = tx
        .query_row(
            "SELECT project FROM aws_datazone_asset_types WHERE domain=? AND name=?",
            params![d.arn, ty],
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(|| {
            missing(format!(
                "Asset type {ty} does not exist in domain {}.",
                d.id
            ))
        })?;
    if owner != p.arn {
        return Err(invalid(format!("Asset type {ty} belongs to another project.")).into());
    }
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_datazone_assets WHERE domain=?",
        [&d.arn],
        |r| r.get(0),
    )?;
    if count >= 256 {
        return Err(quota("A domain holds at most 256 assets in the simulator.").into());
    }
    let id = attach::issue(q, "alnum:14")?;
    write::exactly_one(tx.execute(
        "INSERT INTO aws_datazone_assets(id,domain,project,type_name,latest,seq)
          VALUES(?,?,?,?,1,?)",
        params![id, d.arn, p.arn, ty, write::next_seq(tx)?],
    ))?;
    Ok(id)
}

fn asset(
    q: &mut Lookup,
    input: &Input,
    tx: &Transaction,
    d: &store::Row,
    now: i64,
) -> Result<Value> {
    let op = q.call.name;
    let id = if op == "CreateAsset" {
        create(q, tx, d)?
    } else {
        text(q.input, "identifier").to_owned()
    };
    let (owner, ty, latest): (String, String, i64) = tx
        .query_row(
            "SELECT project,type_name,latest FROM aws_datazone_assets WHERE id=? AND domain=?",
            params![id, d.arn],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .optional()?
        .ok_or_else(|| missing(format!("Asset {id} does not exist in domain {}.", d.id)))?;
    let p = project(q, tx, d, &owner)?;
    // The schema cascades asset deletion into listings. Stay clear of any
    // published or previously published resource, including inactive listings.
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_datazone_listings WHERE asset=?)",
        [&id],
        |r| r.get::<_, bool>(0),
    )? {
        return Err(unsupported().into());
    }
    let mut revision = latest;
    match op {
        "DeleteAsset" => {
            write::exactly_one(tx.execute(
                "DELETE FROM aws_datazone_assets WHERE domain=? AND id=? AND project=?",
                params![d.arn, id, owner],
            ))?;
            return Ok(json!({}));
        }
        "ListAssetRevisions" => {
            let limit = match input.get("maxResults") {
                Some(Canonical::Integer(n)) => *n,
                _ => 50,
            };
            let mut stmt = tx.prepare(
                "SELECT revision,created_ms,created_by
                  FROM aws_datazone_asset_revisions
                  WHERE asset=? ORDER BY revision LIMIT ?",
            )?;
            let mut rows = stmt.query(params![id, limit + 1])?;
            let mut items = vec![];
            while let Some(r) = rows.next()? {
                if items.len() as i64 >= limit {
                    return Err(unsupported().into());
                }
                items.push(json!({
                    "id":id,
                    "domainId": d.id,
                    "revision": r.get::<_,i64>(0)?.to_string(),
                    "createdAt": timestamp(r.get(1)?)?,
                    "createdBy": r.get::<_,String>(2)?
                }))
            }
            return Ok(json!({"items":items}));
        }
        "CreateAsset" | "CreateAssetRevision" => {
            if op == "CreateAssetRevision" {
                if latest >= 32 {
                    return Err(
                        conflict("An asset keeps at most 32 revisions in the simulator.").into(),
                    );
                }
                revision += 1;
                write::exactly_one(tx.execute(
                    "UPDATE aws_datazone_assets SET latest=?
                      WHERE id=? AND domain=? AND project=? AND latest=?",
                    params![revision, id, d.arn, owner, latest],
                ))?;
            }
            write::exactly_one(tx.execute(
"INSERT INTO aws_datazone_asset_revisions(asset,revision,name,description,created_ms,created_by)
  VALUES(?,?,?,?,?,?)",
params![id,revision,text(q.input,"name"),text(q.input,"description"),now,q.call.principal]))?;
        }
        "GetAsset" => {
            if let Some(Raw::String(v)) = q.input.get("revision") {
                revision = v
                    .parse::<i64>()
                    .ok()
                    .filter(|n| *n > 0 && *n <= latest && n.to_string() == *v)
                    .ok_or_else(|| missing(format!("Asset {id} has no revision {v}.")))?;
            }
        }
        _ => return Err(unsupported().into()),
    }
    let (name, desc, ms, by, first, creator): (String, String, i64, String, i64, String) = tx
        .query_row(
            "SELECT r.name,r.description,r.created_ms,r.created_by,f.created_ms,f.created_by
              FROM aws_datazone_asset_revisions r
              JOIN aws_datazone_asset_revisions f ON f.asset=r.asset AND f.revision=1
              WHERE r.asset=? AND r.revision=?",
            params![id, revision],
            |r| {
                Ok((
                    r.get(0)?,
                    r.get(1)?,
                    r.get(2)?,
                    r.get(3)?,
                    r.get(4)?,
                    r.get(5)?,
                ))
            },
        )?;
    let mut view = json!({
        "id":id,
        "domainId": d.id,
        "name": name,
        "owningProjectId": p.id,
        "typeIdentifier": ty,
        "typeRevision": "1",
        "revision": revision.to_string(),
        "formsOutput": [],
        "createdAt": timestamp(ms)?,
        "createdBy": by,
        "firstRevisionCreatedAt": timestamp(first)?,
        "firstRevisionCreatedBy": creator
    });
    if !desc.is_empty() {
        view["description"] = json!(desc)
    }
    Ok(view)
}
