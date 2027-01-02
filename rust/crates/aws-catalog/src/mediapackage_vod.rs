//! Packaging metadata only. No asset access, key requests, manifests or delivery.
use crate::{
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    raw::{Fault, Raw},
    references,
    store::{self, Row, read, write},
    value::Failure,
};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::Connection;
use serde_json::Value;
use std::collections::BTreeMap;

const MODEL: &str = "mediapackage-vod";
const CONFIG: &str = "packagingConfiguration";
const PACKAGES: [&str; 4] = ["HlsPackage", "DashPackage", "MssPackage", "CmafPackage"];

pub(crate) fn handles(model: &str, name: &str, spec: &Value) -> bool {
    model == MODEL
        && matches!(
            name,
            "CreatePackagingConfiguration"
                | "DescribePackagingConfiguration"
                | "ListPackagingConfigurations"
                | "DeletePackagingConfiguration"
        )
        && spec["Name"] == name
        && spec["Kind"] == "native"
        && spec["Handle"] == format!("{MODEL}.{name}.handle")
        && spec.as_object().is_some_and(|m| m.len() == 3)
}
pub(crate) fn group_delete(model: &str, spec: &Value) -> bool {
    model == MODEL
        && spec["Name"] == "DeletePackagingGroup"
        && spec["Kind"] == "delete"
        && spec["Resource"] == "packagingGroup"
        && spec["Lookup"] == "Id"
        && spec["CheckInUse"] == "mediapackage-vod.DeletePackagingGroup.checkInUse"
        && spec.as_object().is_some_and(|m| m.len() == 5)
}
pub(crate) fn tag_check(model: &str, spec: &Value) -> bool {
    model == MODEL
        && spec["Name"] == "TagResource"
        && spec["Kind"] == "tag"
        && spec["Lookup"] == "ResourceArn"
        && spec["Check"] == "mediapackage-vod.TagResource.check"
        && spec.as_object().is_some_and(|m| m.len() == 4)
}
fn invalid(message: impl Into<String>) -> Failure {
    Failure {
        fields: Fields::new(),
        fault: Fault::invalid(message),
        code: Some("UnprocessableEntityException".into()),
    }
}
fn unavailable() -> Failure {
    Fault {
        kind: "unimplemented".into(),
        message: "This VOD configuration is not supported locally.".into(),
    }
    .into()
}
pub(crate) fn group(fields: &Fields) -> Result<(), Failure> {
    if fields.contains_key("Authorization") {
        return Err(unavailable());
    }
    tags(fields)
}
pub(crate) fn tags(fields: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Object(map)) = fields.get("Tags") {
        for (key, v) in map {
            if key
                .as_bytes()
                .get(..4)
                .is_some_and(|p| p.eq_ignore_ascii_case(b"aws:"))
            {
                return Err(invalid(
                    "Tag keys must not start with the reserved prefix aws:.",
                ));
            }
            if key.bytes().any(|b| b.is_ascii_control())
                || matches!(v,Raw::String(s) if s.bytes().any(|b|b.is_ascii_control()))
            {
                return Err(invalid("Tags must not contain control characters."));
            }
        }
        if map.len() > 50 {
            return Err(invalid("At most 50 tags are supported per resource."));
        }
    }
    Ok(())
}
fn string<'a>(fields: &'a Fields, key: &str) -> &'a str {
    match fields.get(key) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}
fn count(db: &Connection, region: &str, group: &str) -> store::Result<i64> {
    Ok(db.query_row(
        "SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=?
        AND json_extract(document,'$.PackagingGroupId')=?",
        [MODEL, region, CONFIG, group],
        |r| r.get(0),
    )?)
}
pub(crate) fn unused(db: &Connection, row: &Row) -> references::Result<()> {
    let n = count(db, &row.region, &row.id)?;
    if n > 0 {
        return Err(invalid(format!(
            "Packaging group {} still has {n} packaging configurations; delete them first.",
            row.id
        ))
        .into());
    }
    Ok(())
}
fn load(db: &Connection, region: &str, kind: &str, id: &str) -> store::Result<Row> {
    match read::find_by(db, MODEL, region, kind, "", id, "id") {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            let label = match kind {
                CONFIG => "Packaging configuration",
                "packagingGroup" => "Packaging group",
                _ => kind,
            };
            Err(store::Error::Modeled(
                Fault {
                    kind: "notfound".into(),
                    message: format!("{label} {id} does not exist."),
                },
                "NotFoundException",
            ))
        }
        other => other,
    }
}
fn view(mut row: Row) -> Fields {
    if !row.tags.is_empty() {
        row.document.insert(
            "Tags".into(),
            Raw::Object(
                row.tags
                    .into_iter()
                    .map(|(k, v)| (k, Raw::String(v)))
                    .collect(),
            ),
        );
    }
    row.document
}
fn create(q: &mut Lookup<'_, '_, '_, '_>, arn: String) -> references::Result<Fields> {
    let region = &q.call.region;
    let id = string(q.input, "Id");
    let group = string(q.input, "PackagingGroupId");
    for s in [id, group] {
        if s.is_empty() || s.contains('/') || s.bytes().any(|b| b.is_ascii_control()) {
            return Err(invalid(
                "Expected a nonempty packaging identifier without slashes or control characters.",
            )
            .into());
        }
    }
    tags(q.input)?;
    let mut labels = BTreeMap::new();
    if let Some(Raw::Object(map)) = q.input.get("Tags") {
        for (k, v) in map {
            let Raw::String(s) = v else {
                return Err(unavailable().into());
            };
            labels.insert(k.clone(), s.clone());
        }
    }
    let mut document = Fields::new();
    for key in PACKAGES {
        if let Some(value) = q.input.get(key) {
            if matches!(value,Raw::Object(o) if o.contains_key("Encryption")) {
                return Err(invalid("Package encryption is unsupported.").into());
            }
            document.insert(key.into(), value.clone());
        }
    }
    q.auth.authorize("*")?;
    if !labels.is_empty() {
        q.auth.action("mediapackage-vod:TagResource", &arn)?;
    }
    let stamp = q
        .env
        .now
        .replace_nanosecond(0)
        .map_err(|_| store::Error::Invalid("VOD timestamp"))?
        .format(&time::format_description::well_known::Rfc3339)
        .map_err(|_| store::Error::Invalid("VOD timestamp"))?;
    for (key, value) in [
        ("Arn", arn.as_str()),
        ("Id", id),
        ("PackagingGroupId", group),
        ("CreatedAt", &stamp),
    ] {
        document.insert(key.into(), Raw::String(value.into()));
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    load(&tx, region, "packagingGroup", group)?;
    match read::find_by(&tx, MODEL, region, CONFIG, "", id, "id") {
        Ok(_) => {
            return Err(invalid(format!("Packaging configuration {id} already exists.")).into());
        }
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {}
        Err(e) => return Err(e.into()),
    }
    if count(&tx, region, group)? >= 10 {
        return Err(store::Error::Modeled(
            Fault {
                kind: "limit".into(),
                message: "A packaging group has at most 10 packaging configurations.".into(),
            },
            "TooManyRequestsException",
        )
        .into());
    }
    let row = Row {
        service: MODEL.into(),
        region: region.clone(),
        kind: CONFIG.into(),
        id: id.into(),
        name: id.into(),
        arn,
        document,
        tags: labels,
        seq: write::next_seq(&tx)?,
        ..Row::default()
    };
    write::insert_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(view(row))
}
fn list(q: &mut Lookup<'_, '_, '_, '_>) -> references::Result<Fields> {
    q.auth.authorize("*")?;
    let group = string(q.input, "PackagingGroupId");
    let prefix = format!("{}\0{}\0{group}\0", q.call.name, q.call.region);
    let bad = || invalid("NextToken is not a token of this request.");
    let after = if let Some(Raw::String(s)) = q.input.get("NextToken") {
        let raw = URL_SAFE_NO_PAD.decode(s).map_err(|_| bad())?;
        std::str::from_utf8(&raw)
            .ok()
            .and_then(|t| t.strip_prefix(&prefix))
            .and_then(|s| s.parse::<i64>().ok())
            .filter(|n| *n > 0)
            .ok_or_else(bad)?
    } else {
        0
    };
    let max = match q.input.get("MaxResults") {
        Some(Raw::Number(n)) => n
            .parse::<usize>()
            .ok()
            .filter(|v| *v > 0)
            .ok_or_else(unavailable)?,
        _ => 100,
    };
    let mut rows = read::list(q.db, MODEL, &q.call.region, CONFIG, "")?
        .into_iter()
        .filter(|r| {
            r.seq > after && (group.is_empty() || string(&r.document, "PackagingGroupId") == group)
        });
    let mut out = Fields::new();
    let mut last = 0;
    let items = rows
        .by_ref()
        .take(max)
        .map(|r| {
            last = r.seq;
            Raw::Object(view(r))
        })
        .collect();
    out.insert("PackagingConfigurations".into(), Raw::Array(items));
    if rows.next().is_some() {
        out.insert(
            "NextToken".into(),
            Raw::String(URL_SAFE_NO_PAD.encode(format!("{prefix}{last}"))),
        );
    }
    Ok(out)
}
pub(crate) fn run(q: &mut Lookup<'_, '_, '_, '_>) -> references::Result<Fields> {
    let id = string(q.input, "Id");
    let arn = format!(
        "arn:aws:{MODEL}:{}:{}:packaging-configurations/{id}",
        q.call.region, q.env.account
    );
    let fields = match q.call.name {
        "CreatePackagingConfiguration" => create(q, arn),
        "ListPackagingConfigurations" => list(q),
        "DescribePackagingConfiguration" => {
            q.auth.authorize(&arn)?;
            Ok(view(load(q.db, &q.call.region, CONFIG, id)?))
        }
        "DeletePackagingConfiguration" => {
            q.auth.authorize(&arn)?;
            let tx = mutation::begin(q.call.request, q.db)?;
            let row = load(&tx, &q.call.region, CONFIG, id)?;
            write::delete_row(&tx, &row)?;
            mutation::commit(q.call.request, tx)?;
            Ok(Fields::new())
        }
        _ => Err(unavailable().into()),
    }?;
    // REST serializes top-level names. Project nested members to their wire names.
    let model = q.call.service.model();
    let Some(output) = model.operations[q.call.name].output.as_ref() else {
        return Ok(fields);
    };
    let shape = &model.shapes[output];
    Ok(fields
        .into_iter()
        .filter_map(|(name, item)| {
            let member = shape.members.get(&name)?;
            Some((name, crate::value::project(model, &member.shape, &item, 0)?))
        })
        .collect())
}
