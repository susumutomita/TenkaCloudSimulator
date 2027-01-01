//! The operations on the assets of an agent space. The newest state of an asset
//! is its row in the catalog.
use super::{
    ASSET, MODEL, SPACE, TRIGGER, conflict, files, full, invalid, json,
    types::{KINDS, Kind},
    upload::{self, Change, File},
};
use crate::archive::{Part, zip};
use base64::{Engine, engine::general_purpose::STANDARD};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use tenka_sim_aws_catalog::{
    agent_records::{self, find, missing},
    attach::{self, Input, fault, text},
    authorize::internal,
    dispatch::Fields,
    handover::quote,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{
        self, Row, fingerprint, read,
        replay::{self, Intent},
        write,
    },
    value::{Canonical, Failure, stamp},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// A bound of the simulator.
const ASSETS: i64 = 2000;

/// The answer for one version of an asset.
type Step = fn(&Lookup<'_, '_, '_, '_>, &Input, &Connection, &Row, i64) -> Result<Fields>;
type Reader = fn(&Input) -> std::result::Result<Change, Failure>;

fn whole(number: i64) -> Raw {
    Raw::Number(number.to_string())
}

fn string(text: impl Into<String>) -> Raw {
    Raw::String(text.into())
}

fn number(document: &Fields, member: &str) -> i64 {
    match document.get(member) {
        Some(Raw::Number(text)) => text.parse().unwrap_or_default(),
        _ => 0,
    }
}

// ----- changes -----

pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    change(q, input, upload::asset, described)
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    change(q, input, upload::asset, described)
}

pub(super) fn create_file(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    change(q, input, upload::create, file)
}

pub(super) fn update_file(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    change(q, input, upload::update, file)
}

pub(super) fn delete_file(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    change(q, input, upload::delete, |_, _, _, _, _| Ok(Fields::new()))
}

/// Change an asset. The upload is read after the caller is authorized, and
/// before the transaction.
fn change(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    reader: Reader,
    answer: Step,
) -> Result<Fields> {
    agent_records::authorize(q, SPACE, "agentSpaceId")?;
    let change = reader(input)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let space = find(q, &tx, SPACE, "", text(q.input, "agentSpaceId"))?;
    let (id, version) = once(q, &tx, input, &space, change)?;
    let asset = find(q, &tx, ASSET, &space.id, &id)?;
    let out = answer(q, input, &tx, &asset, version)?;
    mutation::commit(q.call.request, tx)?;
    attach::output(q, out)
}

/// Make a change once for a client token. What the token keeps is the ID and
/// the version of the asset, from which the first answer is made again.
fn once(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    input: &Input,
    space: &Row,
    change: Change,
) -> Result<(String, i64)> {
    let model = q.call.service.model();
    let shape = model.operations[q.call.name].input.as_ref();
    let token = shape
        .and_then(|shape| replay::member(false, model.shapes.get(shape)?))
        .unwrap_or_default();
    let digest = fingerprint(input, &[token]).map_err(Failure::from)?;
    let now = q.env.now.unix_timestamp();
    let mut kept = Row {
        service: MODEL.into(),
        region: q.call.region.clone(),
        ..Row::default()
    };
    let intent = Intent::new(&kept, q.call.name, input, token, Some(&digest))?;
    let outcome = match &intent {
        Some(intent) => intent.outcome(tx, now)?,
        None => None,
    };
    if let Some(outcome) = outcome {
        let (id, version) = outcome.split_once(' ').ok_or_else(internal)?;
        let version = version.parse().map_err(|_| internal())?;
        let held = tx
            .query_row(
                "SELECT 1 FROM aws_devops_agent_versions v JOIN aws_catalog_resources r ON r.arn=v.asset WHERE r.service=? AND r.region=? AND r.kind=? AND r.id=? AND v.version=?",
                params![MODEL, q.call.region, ASSET, id, version],
                |_| Ok(()),
            )
            .optional()?;
        return match held {
            Some(()) => Ok((id.into(), version)),
            None => Err(fault(
                "conflict",
                "",
                "The asset version created with this client token no longer exists.",
            )
            .into()),
        };
    }
    let (id, version) = apply(q, tx, space, change)?;
    kept.arn = format!("{id} {version}");
    if let Some(intent) = Intent::new(&kept, q.call.name, input, token, Some(&digest))? {
        intent.record(tx, now)?;
    }
    Ok((id, version))
}

/// Write the next version of an asset, or the first one of a new asset.
fn apply(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    space: &Row,
    mut change: Change,
) -> Result<(String, i64)> {
    let now = stamp::format(attach::clock(q));
    let fresh = q.call.name == "CreateAsset";
    let mut asset = match fresh {
        true => blank(q, space, &now)?,
        false => find(q, tx, ASSET, &space.id, text(q.input, "assetId"))?,
    };
    let kind = Kind::of(text(&asset.document, "assetType"))?;
    let empty = Fields::new();
    let held = match asset.document.get("metadata") {
        Some(Raw::Object(held)) => Some(held),
        _ if fresh => None,
        _ => Some(&empty),
    };
    let mut metadata = kind.merged(held, change.metadata.as_ref())?;
    if change.all && kind.files == 1 {
        return Err(invalid("Only a skill can be a zip archive.").into());
    }
    if let Some((name, description)) = change.front.take().transpose()? {
        metadata.insert("name".into(), Raw::String(name));
        metadata.insert("description".into(), Raw::String(description));
    }
    kind.check(&metadata)?;
    kind.accepts(&change.files)?;
    for (of, id) in kind.names(&metadata) {
        named(tx, &q.call.region, &space.id, of, id)?;
    }
    let version = number(&asset.document, "version") + 1;
    let text = json(&Raw::Object(metadata.clone()))?;
    asset
        .document
        .insert("metadata".into(), Raw::Object(metadata.clone()));
    asset.document.insert("version".into(), whole(version));
    asset.document.insert("updatedAt".into(), string(&now));
    if fresh {
        if read::count_kind(tx, MODEL, &q.call.region, ASSET, &space.id)? >= ASSETS {
            return Err(full(format!(
                "The simulator holds at most {ASSETS} assets in an agent space."
            ))
            .into());
        }
        asset.seq = write::next_seq(tx)?;
        write::insert_unchecked(tx, &asset)?;
    } else {
        write::update_unchecked(tx, &asset)?;
    }
    write::exactly_one(tx.execute(
        "INSERT INTO aws_devops_agent_versions VALUES(?,?,?,?)",
        params![asset.arn, version, text, now],
    ))?;
    let before = files::files(tx, &asset.arn, version - 1)?;
    let edit = files::edit(before, change, kind, &now)?;
    files::write(tx, &asset.arn, version, &edit)?;
    within_limits(q, tx, space, kind, &metadata)?;
    write::within_budget(tx)?;
    Ok((asset.id, version))
}

/// A new asset without metadata.
fn blank(q: &mut Lookup<'_, '_, '_, '_>, space: &Row, now: &str) -> Result<Row> {
    let id = attach::issue(q, "uuid")?;
    let mut asset = Row {
        service: MODEL.into(),
        region: q.call.region.clone(),
        kind: ASSET.into(),
        parent: space.id.clone(),
        id: id.clone(),
        name: id.clone(),
        ..Row::default()
    };
    let pattern = attach::resource(q, ASSET)?["ARN"]
        .as_str()
        .unwrap_or_default();
    asset.arn = q.env.arn(pattern, &asset, Some(space), q.input);
    asset.document = Fields::from([
        ("assetId".into(), string(id)),
        ("assetType".into(), string(text(q.input, "assetType"))),
        ("createdAt".into(), string(now)),
    ]);
    Ok(asset)
}

/// Check that an ID names an asset of a type in a space.
pub(super) fn named(
    db: &Connection,
    region: &str,
    space: &str,
    kind: &str,
    id: &str,
) -> Result<()> {
    match read::find_by(db, MODEL, region, ASSET, space, id, "id") {
        Ok(asset) if text(&asset.document, "assetType") == kind => Ok(()),
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(invalid(format!(
                "{} is not the assetId of a {kind} in this agent space.",
                quote(id)
            ))
            .into())
        }
        Err(error) => Err(error.into()),
    }
}

/// Check what the space holds after a change.
fn within_limits(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    space: &Row,
    kind: &Kind,
    metadata: &Fields,
) -> Result<()> {
    let alike = |key: &str, value: &str| {
        tx.query_row(
            "SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=? AND json_extract(document,'$.assetType')=? AND json_extract(document,?)=?",
            params![MODEL, q.call.region, ASSET, space.id, kind.name, format!("$.{key}"), value],
            |row| row.get::<_, i64>(0),
        )
    };
    if let Some(key) = kind.unique {
        let value = text(metadata, key);
        if alike(&format!("metadata.{key}"), value)? > 1 {
            return Err(conflict(format!(
                "The agent space already has an asset of type {} with the {key} {value}.",
                kind.name
            ))
            .into());
        }
    }
    if let Some(limit) = kind.limit {
        let held = match kind.name {
            "memory" => alike(
                "metadata.memory_store_id",
                text(metadata, "memory_store_id"),
            )?,
            name => alike("assetType", name)?,
        };
        if held > limit {
            return Err(full(format!(
                "There can be at most {limit} assets of type {}.",
                kind.name
            ))
            .into());
        }
    }
    files::within_budget(tx)
}

/// Refuse the deletion of an asset that is still named.
pub(super) fn unused(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    let users: i64 = tx.query_row(
        "SELECT count(*) FROM aws_catalog_resources a WHERE service=?1 AND region=?2 AND parent=?3 AND (
         kind=?4 AND (EXISTS(SELECT 1 FROM json_each(a.document,'$.metadata.skills') WHERE value=?5) OR EXISTS(SELECT 1 FROM json_each(a.document,'$.metadata.memory_stores') WHERE value=?5))
         OR kind=?6 AND json_extract(document,'$.action.task.agent')=?7)",
        params![MODEL, row.region, row.parent, ASSET, row.id, TRIGGER, format!("custom:{}", row.id)],
        |found| found.get(0),
    )?;
    if users > 0 {
        return Err(fault(
            "dependents",
            "ConflictException",
            format!(
                "{users} custom agents or triggers name the asset {}.",
                row.id
            ),
        )
        .into());
    }
    Ok(())
}

/// Delete the memories of a store with it, as the console does.
pub(super) fn forget(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=? AND json_extract(document,'$.metadata.memory_store_id')=?",
        params![MODEL, row.region, ASSET, row.parent, row.id],
    )?;
    Ok(())
}

// ----- reads -----

pub(super) fn kinds(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let items = (1..).zip(KINDS).collect();
    let view = |(_, kind): &(i64, &Kind)| {
        Fields::from([
            ("assetType".into(), string(kind.name)),
            ("description".into(), string(kind.says)),
        ])
    };
    let out = agent_records::page(q, input, "items", items, |(at, _)| *at, false, view)?;
    attach::output(q, out)
}

pub(super) fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    view(q, input, described)
}

pub(super) fn list_versions(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    view(q, input, |q, input, db, asset, _| {
        let versions = files::versions(db, &asset.arn, 0)?;
        let view = |version: &files::Version| {
            Fields::from([
                ("version".into(), whole(version.number)),
                ("createdAt".into(), string(&version.created)),
                ("updatedAt".into(), string(&version.created)),
            ])
        };
        agent_records::page(q, input, "items", versions, |v| v.number, false, view)
    })
}

pub(super) fn list_files(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    view(q, input, |q, input, db, asset, version| {
        files::versions(db, &asset.arn, version)?;
        let held = files::files(db, &asset.arn, version)?;
        let view = |file: &File| shown(file, version);
        agent_records::page(q, input, "items", held, |file| file.id, false, view)
    })
}

pub(super) fn get_file(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    view(q, input, file)
}

/// Pack the files of a version into an archive. The same version always gives
/// the same bytes.
pub(super) fn get_content(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    view(q, input, |_, _, db, asset, version| {
        let versions = files::versions(db, &asset.arn, version)?;
        let version_row = versions.first().ok_or_else(internal)?;
        let made = OffsetDateTime::parse(&version_row.created, &Rfc3339).map_err(|_| internal())?;
        let held = files::files(db, &asset.arn, version)?;
        let bodies = held
            .iter()
            .map(|file| files::content(db, &asset.arn, file))
            .collect::<Result<Vec<_>>>()?;
        let parts = held.iter().zip(&bodies).map(|(file, body)| Part {
            name: &file.path,
            data: body,
            modified: Some(made),
        });
        let data = zip(&parts.collect::<Vec<_>>()).map_err(|_| internal())?;
        let content = Fields::from([("zipFile".into(), Raw::String(STANDARD.encode(data)))]);
        Ok(Fields::from([
            ("content".into(), Raw::Object(content)),
            ("version".into(), whole(version_row.number)),
        ]))
    })
}

fn view(q: &mut Lookup<'_, '_, '_, '_>, input: &Input, step: Step) -> Result<Fields> {
    super::reads(q, |q, space| {
        let asset = find(q, q.db, ASSET, &space.id, text(q.input, "assetId"))?;
        let version = match input.get("assetVersion") {
            Some(Canonical::Integer(asked)) => *asked,
            _ => number(&asset.document, "version"),
        };
        step(q, input, q.db, &asset, version)
    })
}

fn described(
    _: &Lookup<'_, '_, '_, '_>,
    _: &Input,
    db: &Connection,
    asset: &Row,
    version: i64,
) -> Result<Fields> {
    let versions = files::versions(db, &asset.arn, version)?;
    let stored = versions.first().ok_or_else(internal)?;
    let held = |member: &str| asset.document.get(member).cloned().unwrap_or(Raw::Null);
    let view = Fields::from([
        ("assetId".into(), string(&asset.id)),
        ("assetType".into(), held("assetType")),
        (
            "metadata".into(),
            Raw::Object(files::metadata(&stored.metadata)?),
        ),
        ("version".into(), whole(version)),
        ("createdAt".into(), held("createdAt")),
        ("updatedAt".into(), string(&stored.created)),
    ]);
    Ok(Fields::from([("asset".into(), Raw::Object(view))]))
}

fn shown(file: &File, version: i64) -> Fields {
    let mut out = Fields::from([
        ("path".into(), string(&file.path)),
        ("version".into(), whole(version)),
        ("createdAt".into(), string(&file.created)),
        ("updatedAt".into(), string(&file.updated)),
    ]);
    if let Some(metadata) = file
        .metadata
        .clone()
        .filter(|metadata| !metadata.is_empty())
    {
        out.insert("metadata".into(), Raw::Object(metadata));
    }
    out
}

fn file(
    q: &Lookup<'_, '_, '_, '_>,
    _: &Input,
    db: &Connection,
    asset: &Row,
    version: i64,
) -> Result<Fields> {
    files::versions(db, &asset.arn, version)?;
    let path = text(q.input, "path");
    let held = files::files(db, &asset.arn, version)?;
    let file = held
        .iter()
        .find(|file| file.path == path)
        .ok_or_else(|| missing("file", path))?;
    let body = files::content(db, &asset.arn, file)?;
    let content = match file.text {
        true => (
            "text".into(),
            string(String::from_utf8(body).map_err(|_| internal())?),
        ),
        false => ("bytes".into(), Raw::String(STANDARD.encode(body))),
    };
    let mut out = shown(file, version);
    out.insert("content".into(), Raw::Object(Fields::from([content])));
    Ok(Fields::from([("file".into(), Raw::Object(out))]))
}
