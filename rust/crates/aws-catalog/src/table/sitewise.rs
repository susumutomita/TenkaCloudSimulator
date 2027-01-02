//! Local SiteWise definitions without property ingestion or device interaction.
use crate::{
    attach::{self, Attachment, Hook, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, Row, page, read, write},
    value::Failure,
};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};

const SERVICE: &str = "iotsitewise";
const MODEL: &str = "assetModel";
const ASSET: &str = "asset";
pub(crate) const HOOKS: &[Attachment] = &[
    ("iotsitewise.CreateAssetModel.handle", Hook::Handle(serve)),
    ("iotsitewise.DescribeAssetModel.handle", Hook::Handle(serve)),
    ("iotsitewise.ListAssetModels.handle", Hook::Handle(serve)),
    ("iotsitewise.DeleteAssetModel.handle", Hook::Handle(serve)),
    ("iotsitewise.CreateAsset.handle", Hook::Handle(serve)),
    ("iotsitewise.DescribeAsset.handle", Hook::Handle(serve)),
    ("iotsitewise.ListAssets.handle", Hook::Handle(serve)),
    ("iotsitewise.DeleteAsset.handle", Hook::Handle(serve)),
    ("iotsitewise.AssociateAssets.handle", Hook::Handle(serve)),
    ("iotsitewise.DisassociateAssets.handle", Hook::Handle(serve)),
    (
        "iotsitewise.ListAssociatedAssets.handle",
        Hook::Handle(serve),
    ),
];

fn invalid(msg: impl Into<String>) -> Failure {
    attach::fault("validation", "InvalidRequestException", msg)
}

fn absent(msg: impl Into<String>) -> Failure {
    attach::fault("notfound", "ResourceNotFoundException", msg)
}

fn limit(msg: &str) -> Failure {
    attach::fault("limit", "LimitExceededException", msg)
}

fn unsupported() -> Failure {
    attach::fault(
        "unimplemented",
        "",
        "Only local definitions without properties or tags on creation are supported.",
    )
}

fn conflict(row: &Row, exists: bool, msg: String) -> Failure {
    let code = if exists {
        "ResourceAlreadyExistsException"
    } else {
        "ConflictingOperationException"
    };
    let mut e = attach::fault("conflict", code, msg);
    e.fields
        .insert("resourceId".into(), Raw::String(row.id.clone()));
    e.fields
        .insert("resourceArn".into(), Raw::String(row.arn.clone()));
    e
}

fn check_id(key: &str, id: &str) -> Result<()> {
    if id.starts_with("externalId:") {
        return Err(attach::fault(
            "unsupported",
            "InvalidRequestException",
            format!("{key}: external IDs are not supported by the simulator."),
        )
        .into());
    }
    if id.len() != 36
        || id == "00000000-0000-0000-0000-000000000000"
        || !id.bytes().enumerate().all(|(i, b)| {
            if matches!(i, 8 | 13 | 18 | 23) {
                b == b'-'
            } else {
                b.is_ascii_digit() || matches!(b, b'a'..=b'f')
            }
        })
    {
        return Err(invalid(format!("{key} must be a UUID.")).into());
    }
    Ok(())
}

fn id(q: &mut Lookup, value: &Value, key: &str) -> Result<String> {
    if let Some(v) = value.as_str() {
        check_id(key, v)?;
        Ok(v.into())
    } else {
        attach::issue(q, "uuid")
    }
}

fn path(kind: &str) -> &str {
    if kind == MODEL {
        "asset-model"
    } else {
        "asset"
    }
}

fn arn(q: &Lookup, kind: &str, id: &str) -> String {
    format!(
        "arn:aws:iotsitewise:{}:{}:{}/{id}",
        q.call.region,
        q.env.account,
        path(kind)
    )
}

fn find(q: &Lookup, db: &Connection, kind: &str, id: &str) -> Result<Option<Row>> {
    match read::find_by(db, SERVICE, &q.call.region, kind, "", id, "id") {
        Ok(r) if r.arn == arn(q, kind, id) => Ok(Some(r)),
        Ok(_) => Err(internal().into()),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(e) => Err(e.into()),
    }
}

fn load(q: &Lookup, db: &Connection, kind: &str, id: &str) -> Result<Row> {
    find(q, db, kind, id)?
        .ok_or_else(|| absent(format!("The {} {id} was not found.", path(kind))).into())
}

fn millis(q: &Lookup) -> i64 {
    q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64
}

fn state(q: &Lookup, d: &Value) -> Result<&'static str> {
    let phase = d["Phase"]
        .as_str()
        .filter(|s| !s.is_empty())
        .ok_or_else(internal)?;
    let since = d["Since"].as_i64().ok_or_else(internal)?;
    Ok(
        if phase == "CREATING" && millis(q).saturating_sub(since) < 2000 {
            "CREATING"
        } else {
            "ACTIVE"
        },
    )
}

fn hierarchies(d: &Value) -> Result<&[Value]> {
    let properties = d["Properties"].as_array().ok_or_else(internal)?;
    if !properties.is_empty() {
        return Err(unsupported().into());
    }
    Ok(d["Hierarchies"].as_array().ok_or_else(internal)?)
}

fn model_doc(q: &Lookup, db: &Connection, d: &Value) -> Result<Value> {
    let row =
        find(q, db, MODEL, d["Model"].as_str().ok_or_else(internal)?)?.ok_or_else(internal)?;
    let model = attach::plain(&row.document)?;
    state(q, &model)?;
    Ok(model)
}

fn active(q: &Lookup, r: &Row, d: &Value, label: &str) -> Result<()> {
    let status = state(q, d)?;
    if status != "ACTIVE" {
        return Err(conflict(
            r,
            false,
            format!("{label} {} is {status}; it must be ACTIVE.", r.id),
        )
        .into());
    }
    Ok(())
}

fn asset_count(q: &Lookup, db: &Connection, model: &str) -> Result<i64> {
    Ok(db.query_row(
        "SELECT count(*) FROM aws_catalog_resources WHERE service='iotsitewise'
         AND region=? AND kind='asset' AND json_extract(document,'$.Model')=?",
        params![q.call.region, model],
        |r| r.get(0),
    )?)
}

fn model_fields(q: &mut Lookup, body: &Value, ident: &str, doc: &mut Value) -> Result<()> {
    if body["assetModelType"]
        .as_str()
        .is_some_and(|t| t != "ASSET_MODEL")
    {
        return Err(attach::fault(
            "unsupported",
            "InvalidRequestException",
            "Only the ASSET_MODEL type is supported by the simulator.",
        )
        .into());
    }
    for field in ["assetModelProperties", "assetModelCompositeModels"] {
        if let Some(v) = body[field].as_array() {
            if field == "assetModelProperties" && v.len() > 500 {
                return Err(limit("An asset model has at most 500 properties.").into());
            }
            if !v.is_empty() {
                return Err(unsupported().into());
            }
        }
    }
    let mut hs = Vec::new();
    if let Some(items) = body["assetModelHierarchies"].as_array() {
        if items.len() > 30 {
            return Err(limit("An asset model has at most 30 hierarchy definitions.").into());
        }
        let mut ids = std::collections::BTreeSet::from([ident.to_owned()]);
        for h in items {
            if h.get("externalId").is_some() {
                return Err(unsupported().into());
            }
            let child = h["childAssetModelId"].as_str().ok_or_else(internal)?;
            check_id("childAssetModelId", child)?;
            let hid = id(q, &h["id"], "hierarchy id")?;
            if !ids.insert(hid.clone()) {
                return Err(invalid(format!("The hierarchy id {hid} is used twice.")).into());
            }
            hs.push(json!({"ID":hid,"Name":h["name"],"Child":child}));
        }
    }
    doc["Properties"] = json!([]);
    doc["Hierarchies"] = hs.into();
    Ok(())
}

fn check_new_row(q: &Lookup, tx: &Transaction, row: &Row, doc: &Value) -> Result<()> {
    let region = &q.call.region;
    if row.kind == MODEL {
        let rows = read::list(tx, SERVICE, region, MODEL, "")?;
        if rows.len() >= 10000 {
            return Err(limit("A Region has at most 10000 asset models.").into());
        }
        for r in rows {
            if r.name == row.name {
                return Err(conflict(
                    &r,
                    true,
                    format!("An asset model named {} already exists.", row.name),
                )
                .into());
            }
            if r.id == row.id {
                return Err(conflict(
                    &r,
                    true,
                    format!("An asset model with ID {} already exists.", row.id),
                )
                .into());
            }
        }
        for h in hierarchies(doc)? {
            let child = h["Child"].as_str().ok_or_else(internal)?;
            if child != row.id && find(q, tx, MODEL, child)?.is_none() {
                return Err(absent(format!("Asset model {child} was not found.")).into());
            }
        }
    } else {
        let model = text(q.input, "assetModelId");
        let m = load(q, tx, MODEL, model)?;
        let d = attach::plain(&m.document)?;
        active(q, &m, &d, "Asset model")?;
        hierarchies(&d)?;
        if let Some(r) = find(q, tx, ASSET, &row.id)? {
            return Err(conflict(
                &r,
                true,
                format!("An asset with ID {} already exists.", row.id),
            )
            .into());
        }
        if asset_count(q, tx, model)? >= 10000 {
            return Err(limit("An asset model has at most 10000 assets.").into());
        }
    }
    Ok(())
}

fn create(q: &mut Lookup, input: &Input, tx: &Transaction, kind: &str) -> Result<Value> {
    let body = attach::plain(q.input)?;
    let mut doc = json!({});
    let now = millis(q);
    for key in ["CreatedMS", "UpdatedMS", "Since"] {
        doc[key] = now.into()
    }
    doc["Phase"] = "CREATING".into();
    for field in ["Name", "Description"] {
        let key = format!("{kind}{field}");
        let v = text(q.input, &key);
        if v.chars().any(|c| c.is_ascii_control()) {
            return Err(invalid(format!("{key} must not contain control characters.")).into());
        }
        if field == "Description" && !v.is_empty() {
            doc[field] = v.into()
        }
    }
    let key = format!("{kind}Id");
    let ident = id(q, &body[&key], &key)?;
    let name = text(q.input, &format!("{kind}Name")).to_owned();
    if body.get("tags").is_some() {
        return Err(unsupported().into());
    }
    if kind == MODEL {
        model_fields(q, &body, &ident, &mut doc)?;
        q.auth.authorize("*")?;
    } else {
        let model = text(q.input, "assetModelId");
        check_id("assetModelId", model)?;
        doc["Model"] = model.into();
        q.auth.authorize(&arn(q, MODEL, model))?;
    }
    let region = &q.call.region;
    let mut row = Row {
        service: SERVICE.into(),
        region: region.clone(),
        kind: kind.into(),
        arn: arn(q, kind, &ident),
        name,
        id: ident,
        document: attach::document(&doc)?,
        ..Default::default()
    };
    let token = text(q.input, "clientToken");
    let time = q.env.now.unix_timestamp();
    let cutoff = time - store::replay::lifetime(SERVICE, q.call.name);
    let digest = store::fingerprint(input, &["clientToken"]).map_err(Failure::from)?;
    if !token.is_empty() {
        let prior = tx
            .query_row(
                "SELECT fingerprint,arn FROM aws_catalog_idempotency WHERE service=? AND region=?
                 AND operation=? AND token=? AND created>?",
                params![SERVICE, region, q.call.name, token, cutoff],
                |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)),
            )
            .optional()?;
        if let Some((fp, target)) = prior {
            if fp != digest {
                return Err(invalid(
                    "The client token was already used with different parameters.",
                )
                .into());
            }
            let id = target
                .strip_prefix(&arn(q, kind, ""))
                .ok_or_else(internal)?;
            let old = find(q, tx, kind, id)?.ok_or_else(|| {
                invalid(if kind == MODEL {
                    "The client token names an asset model that no longer exists."
                } else {
                    "The client token names an asset that no longer exists."
                })
            })?;
            return created(q, &old);
        }
    }
    check_new_row(q, tx, &row, &doc)?;
    row.seq = write::next_seq(tx)?;
    write::insert_row(tx, &row)?;
    if !token.is_empty() {
        tx.execute(
            "DELETE FROM aws_catalog_idempotency WHERE service=? AND created<=?",
            params![SERVICE, cutoff],
        )?;
        if tx.query_row("SELECT count(*) FROM aws_catalog_idempotency", [], |r| {
            r.get::<_, i64>(0)
        })? >= 10000
        {
            return Err(limit("The simulator client-token budget is exhausted.").into());
        }
        write::exactly_one(tx.execute(
            "INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)",
            params![SERVICE, region, q.call.name, token, digest, row.arn, time],
        ))?;
    }
    created(q, &row)
}

fn created(q: &Lookup, r: &Row) -> Result<Value> {
    let status = state(q, &attach::plain(&r.document)?)?;
    Ok(json!({
        (format!("{}Id", r.kind)): r.id,
        (format!("{}Arn", r.kind)): r.arn,
        (format!("{}Status", r.kind)): {"state":status}
    }))
}

fn view(q: &Lookup, db: &Connection, r: &Row, summary: bool) -> Result<Value> {
    if r.arn != arn(q, &r.kind, &r.id) {
        return Err(internal().into());
    }
    let d = attach::plain(&r.document)?;
    let model = r.kind == MODEL;
    let mut out = if summary {
        json!({"id":r.id,"arn":r.arn,"name":r.name})
    } else {
        created(q, r)?
    };
    let status = json!({"state":state(q,&d)?});
    if summary {
        out["status"] = status
    } else {
        out[format!("{}Name", r.kind)] = r.name.clone().into();
        out[format!("{}Properties", r.kind)] = json!([]);
        out[format!("{}CompositeModels", r.kind)] = json!([]);
    }
    for (key, short, long) in [
        ("CreatedMS", "creationDate", "CreationDate"),
        ("UpdatedMS", "lastUpdateDate", "LastUpdateDate"),
        ("Description", "description", "Description"),
    ] {
        let v = if key == "Description" {
            if !d[key].is_string() || d[key] == "" {
                continue;
            }
            d[key].clone()
        } else {
            json!(d[key].as_i64().ok_or_else(internal)? as f64 / 1000.)
        };
        let field = if summary {
            short.to_string()
        } else {
            format!("{}{long}", r.kind)
        };
        out[field] = v;
    }
    if model {
        out["assetModelType"] = "ASSET_MODEL".into();
        if !summary {
            out["assetModelHierarchies"] = Value::Array(
                hierarchies(&d)?
                    .iter()
                    .map(|h| json!({"id":h["ID"],"name":h["Name"],"childAssetModelId":h["Child"]}))
                    .collect(),
            )
        }
    } else {
        let m = model_doc(q, db, &d)?;
        out["assetModelId"] = d["Model"].clone();
        out[if summary {
            "hierarchies"
        } else {
            "assetHierarchies"
        }] = Value::Array(
            hierarchies(&m)?
                .iter()
                .map(|h| json!({"id":h["ID"],"name":h["Name"]}))
                .collect(),
        );
    }
    Ok(out)
}

fn remove(q: &Lookup, tx: &Transaction, r: &Row) -> Result<Value> {
    if r.kind == MODEL {
        let n = asset_count(q, tx, &r.id)?;
        if n > 0 {
            return Err(conflict(
                r,
                false,
                format!("Delete the {n} assets of asset model {} first.", r.id),
            )
            .into());
        }
        for other in read::list(tx, SERVICE, &q.call.region, MODEL, "")? {
            if other.id == r.id {
                continue;
            }
            let d = attach::plain(&other.document)?;
            for h in d["Hierarchies"].as_array().ok_or_else(internal)? {
                if h["Child"] == r.id {
                    return Err(conflict(
                        r,
                        false,
                        format!(
                            "Asset model {} names this model in hierarchy {}.",
                            other.id,
                            h["Name"].as_str().ok_or_else(internal)?
                        ),
                    )
                    .into());
                }
            }
        }
        hierarchies(&attach::plain(&r.document)?)?;
    } else {
        if tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_sitewise_links WHERE child=?1 OR parent=?1)",
            [&r.arn],
            |row| row.get::<_, bool>(0),
        )? {
            return Err(conflict(
                r,
                false,
                format!(
                    "Disassociate asset {} from its parent and children first.",
                    r.id
                ),
            )
            .into());
        }
        // A foreign-key cascade must never erase property data through this adapter.
        if tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_sitewise_values WHERE asset=?)",
            [&r.arn],
            |row| row.get::<_, bool>(0),
        )? {
            return Err(unsupported().into());
        }
        hierarchies(&model_doc(q, tx, &attach::plain(&r.document)?)?)?;
    }
    write::delete_row(tx, r)?;
    Ok(json!({(format!("{}Status",r.kind)):{"state":"DELETING"}}))
}

fn link(q: &Lookup, tx: &Transaction, parent: &Row) -> Result<Value> {
    let hid = text(q.input, "hierarchyId");
    let cid = text(q.input, "childAssetId");
    let child = load(q, tx, ASSET, cid)?;
    let pid = &parent.id;
    let p = attach::plain(&parent.document)?;
    let c = attach::plain(&child.document)?;
    let m = model_doc(q, tx, &p)?;
    let hs = hierarchies(&m)?;
    hierarchies(&model_doc(q, tx, &c)?)?;
    if q.call.name == "DisassociateAssets" {
        if tx.execute(
            "DELETE FROM aws_sitewise_links WHERE child=? AND parent=? AND hierarchy=?",
            params![child.arn, parent.arn, hid],
        )? == 0
        {
            return Err(absent(format!(
                "Asset {cid} is not associated to {pid} through hierarchy {hid}."
            ))
            .into());
        }
        return Ok(json!({}));
    }
    active(q, parent, &p, "Asset")?;
    active(q, &child, &c, "Asset")?;
    let h = hs.iter().find(|h| h["ID"] == hid).ok_or_else(|| {
        invalid(format!(
            "Hierarchy {hid} is not defined by the parent asset's model."
        ))
    })?;
    if h["Child"] != c["Model"] {
        return Err(invalid(format!(
            "Hierarchy {hid} accepts assets of asset model {}.",
            h["Child"].as_str().ok_or_else(internal)?
        ))
        .into());
    }
    if let Some((current, hierarchy)) = tx
        .query_row(
            "SELECT parent,hierarchy FROM aws_sitewise_links WHERE child=?",
            [&child.arn],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)),
        )
        .optional()?
    {
        if current == parent.arn && hierarchy == hid {
            return Err(conflict(
                &child,
                true,
                format!("Asset {cid} is already associated through hierarchy {hid}."),
            )
            .into());
        }
        return Err(invalid(format!("Asset {cid} already has a parent asset.")).into());
    }
    let cycle: bool = tx.query_row(
        "WITH RECURSIVE ancestors(arn) AS (VALUES(?1) UNION
         SELECT parent FROM aws_sitewise_links JOIN ancestors ON child=arn)
         SELECT EXISTS(SELECT 1 FROM ancestors WHERE arn=?2)",
        params![parent.arn, child.arn],
        |r| r.get(0),
    )?;
    if cycle {
        return Err(invalid(format!(
            "Associating asset {cid} under {pid} would create a cycle."
        ))
        .into());
    }
    if tx.query_row(
        "SELECT count(*) FROM aws_sitewise_links WHERE parent=?",
        [&parent.arn],
        |r| r.get::<_, i64>(0),
    )? >= 2000
    {
        return Err(limit("A parent asset has at most 2000 child assets.").into());
    }
    write::exactly_one(tx.execute(
        "INSERT INTO aws_sitewise_links(child,parent,hierarchy,seq) VALUES(?,?,?,?)",
        params![child.arn, parent.arn, hid, write::next_seq(tx)?],
    ))?;
    Ok(json!({}))
}

fn associated(q: &Lookup, db: &Connection, id: &str, after: i64) -> Result<Vec<Row>> {
    let target = load(q, db, ASSET, id)?;
    let model = model_doc(q, db, &attach::plain(&target.document)?)?;
    let hid = text(q.input, "hierarchyId");
    let parent = text(q.input, "traversalDirection") == "PARENT";
    if !parent && !hid.is_empty() && !hierarchies(&model)?.iter().any(|h| h["ID"] == hid) {
        return Err(invalid(format!(
            "Hierarchy {hid} is not defined by the asset's model."
        ))
        .into());
    }
    let sql = if parent {
        "SELECT parent,seq FROM aws_sitewise_links WHERE child=?1 AND (?2='' OR hierarchy=?2) AND seq>?3 ORDER BY seq"
    } else {
        "SELECT child,seq FROM aws_sitewise_links WHERE parent=?1 AND (?2='' OR hierarchy=?2) AND seq>?3 ORDER BY seq"
    };
    let mut stmt = db.prepare(sql)?;
    let mut rows = stmt.query(params![target.arn, hid, after])?;
    let mut out = vec![];
    while let Some(row) = rows.next()? {
        let target: String = row.get(0)?;
        let id = target
            .strip_prefix(&arn(q, ASSET, ""))
            .ok_or_else(internal)?;
        let mut item = load(q, db, ASSET, id)?;
        item.seq = row.get(1)?;
        out.push(item);
    }
    Ok(out)
}

fn list(q: &mut Lookup, db: &Connection, scope: &str) -> Result<Value> {
    let region = &q.call.region;
    let model = text(q.input, "assetModelId");
    let filter = text(q.input, "filter");
    let target = match scope {
        "associated" => arn(q, ASSET, text(q.input, "assetId")),
        ASSET if !model.is_empty() => arn(q, MODEL, model),
        ASSET if matches!(filter, "" | "ALL") => {
            return Err(invalid("assetModelId is required when filter is ALL.").into());
        }
        _ => "*".into(),
    };
    let after = if let Some(Raw::String(token)) = q.input.get("nextToken") {
        page::page_after(token, q.call.name, region, scope)
            .ok_or_else(|| invalid("The nextToken does not belong to this request."))?
    } else {
        0
    };
    let limit = match q.input.get("maxResults") {
        Some(Raw::Number(n)) => n.parse::<usize>().map_err(|_| internal())?,
        None => 50,
        _ => return Err(internal().into()),
    };
    if !(1..=250).contains(&limit) {
        return Err(invalid("maxResults must be between 1 and 250.").into());
    }
    q.auth.authorize(&target)?;
    if !model.is_empty() {
        load(q, db, MODEL, model)?;
    }
    let rows = if scope == "associated" {
        associated(q, db, text(q.input, "assetId"), after)?
    } else if matches!(q.input.get("assetModelTypes"),Some(Raw::Array(v)) if !v.contains(&Raw::String("ASSET_MODEL".into())))
    {
        vec![]
    } else {
        read::list(db, SERVICE, region, scope, "")?
    };
    let mut out = json!({});
    let mut items = vec![];
    let mut last = after;
    for r in rows {
        if r.seq <= after || (!model.is_empty() && text(&r.document, "Model") != model) {
            continue;
        }
        if filter == "TOP_LEVEL"
            && db.query_row(
                "SELECT EXISTS(SELECT 1 FROM aws_sitewise_links WHERE child=?)",
                [&r.arn],
                |row| row.get::<_, bool>(0),
            )?
        {
            continue;
        }
        if items.len() == limit {
            out["nextToken"] = page::page_token(q.call.name, region, scope, last).into();
            break;
        }
        items.push(view(q, db, &r, true)?);
        last = r.seq;
    }
    out[if scope == MODEL {
        "assetModelSummaries"
    } else {
        "assetSummaries"
    }] = items.into();
    Ok(out)
}

fn serve(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let op = q.call.name;
    let kind = if op.ends_with("AssetModel") {
        MODEL
    } else {
        ASSET
    };
    for key in [
        "assetModelExternalId",
        "assetExternalId",
        "ifMatch",
        "ifNoneMatch",
        "matchForVersionType",
    ] {
        if q.input.contains_key(key) {
            return Err(attach::fault(
                "unsupported",
                "InvalidRequestException",
                format!("{key} is not supported by the simulator."),
            )
            .into());
        }
    }
    for key in ["assetModelId", "assetId", "childAssetId", "hierarchyId"] {
        if let Some(Raw::String(v)) = q.input.get(key) {
            check_id(key, v)?;
        }
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let out = match op {
        "CreateAssetModel" | "CreateAsset" => create(q, input, &tx, kind)?,
        "ListAssets" => list(q, &tx, ASSET)?,
        "ListAssetModels" => list(q, &tx, MODEL)?,
        "ListAssociatedAssets" => list(q, &tx, "associated")?,
        _ => {
            let id = text(q.input, &format!("{kind}Id"));
            q.auth.authorize(&arn(q, kind, id))?;
            let r = load(q, &tx, kind, id)?;
            match op {
                "DescribeAsset" | "DescribeAssetModel" => view(q, &tx, &r, false)?,
                "DeleteAsset" | "DeleteAssetModel" => remove(q, &tx, &r)?,
                "AssociateAssets" | "DisassociateAssets" => link(q, &tx, &r)?,
                _ => return Err(internal().into()),
            }
        }
    };
    let reply = attach::reply(q, &out)?;
    mutation::commit(q.call.request, tx)?;
    Ok(reply)
}
