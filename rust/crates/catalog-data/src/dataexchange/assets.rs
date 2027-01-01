//! Assets of a revision.
use super::{
    ASSET, Asset, Place, TEXT_BYTES, arn, bad_token, finalized, invalid, millis, page_size,
    printable, read_only, revision, timestamp,
};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{Input, reply, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    references::Result,
    store::{
        page::{page_after, page_token},
        write::exactly_one,
    },
};

const LIST: &str = "ListRevisionAssets";

fn view(q: &Lookup<'_, '_, '_, '_>, place: &Place, asset: &Asset) -> Result<Value> {
    Ok(json!({
        "Arn": arn(q, &format!("{}/assets/{}", place.path(), asset.id)),
        "AssetDetails": {"S3SnapshotAsset": {"Size": asset.size}},
        "AssetType": "S3_SNAPSHOT",
        "CreatedAt": timestamp(asset.created)?,
        "DataSetId": place.data_set,
        "Id": asset.id,
        "Name": asset.name,
        "RevisionId": place.revision,
        "UpdatedAt": timestamp(asset.updated)?,
    }))
}

fn authorize(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Place> {
    let place = Place::read(q.input);
    let target = arn(q, &format!("{}/assets/{}", place.path(), place.asset));
    q.auth.authorize(&target)?;
    Ok(place)
}

pub(super) fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let place = authorize(q)?;
    let (_, found) = revision(q.db, &q.call.region, &place.data_set, &place.revision)?;
    let asset = Asset::load(q.db, &found.arn, &place.asset)?;
    reply(q, &view(q, &place, &asset)?)
}

/// Change one asset in a transaction of its own. A finalized revision is
/// read-only.
fn change(
    q: &mut Lookup<'_, '_, '_, '_>,
    run: impl FnOnce(&Transaction<'_>, &mut Asset) -> rusqlite::Result<usize>,
) -> Result<(Place, Asset)> {
    let place = authorize(q)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let (_, found) = revision(&tx, &q.call.region, &place.data_set, &place.revision)?;
    let mut asset = Asset::load(&tx, &found.arn, &place.asset)?;
    if finalized(&found) {
        return Err(read_only(&place.revision));
    }
    exactly_one(run(&tx, &mut asset))?;
    mutation::commit(q.call.request, tx)?;
    Ok((place, asset))
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "Name").to_owned();
    if !printable(&name, TEXT_BYTES) {
        return Err(invalid(format!(
            "Name must be 1-{TEXT_BYTES} bytes of printable UTF-8."
        ))
        .into());
    }
    let now = millis(q);
    let (place, asset) = change(q, |tx, asset| {
        (asset.name, asset.updated) = (name, now);
        tx.execute(
            "UPDATE aws_dx_assets SET name=?,updated_ms=? WHERE id=? AND seq=?",
            params![asset.name, asset.updated, asset.id, asset.seq],
        )
    })?;
    reply(q, &view(q, &place, &asset)?)
}

pub(super) fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    change(q, |tx, asset| {
        tx.execute(
            "DELETE FROM aws_dx_assets WHERE id=? AND seq=?",
            params![asset.id, asset.seq],
        )
    })?;
    Ok(Fields::new())
}

/// A token carries the last name, so a page goes on behind a deleted asset.
fn token(region: &str, scope: &str, name: &str, seq: i64) -> String {
    name.bytes()
        .fold(page_token(LIST, region, scope, seq), |mut text, byte| {
            use std::fmt::Write;
            let _ = write!(text, "{byte:02x}");
            text
        })
}

fn after(sent: &str, region: &str, scope: &str) -> Option<(String, i64)> {
    let seq = page_after(sent.get(..32)?, LIST, region, scope)?;
    let digits = sent.as_bytes()[32..].chunks(2);
    let bytes = digits
        .map(|pair| u8::from_str_radix(std::str::from_utf8(pair).ok()?, 16).ok())
        .collect::<Option<Vec<_>>>()?;
    let name = String::from_utf8(bytes).ok()?;
    (sent == token(region, scope, &name, seq)).then_some((name, seq))
}

/// By name and then by creation, the last first.
pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let place = Place::read(q.input);
    let target = arn(q, &place.path());
    q.auth.authorize(&target)?;
    let region = &q.call.region;
    let scope = format!("{}/{}", place.data_set, place.revision);
    let sent = text(q.input, "NextToken");
    let from = if sent.is_empty() {
        None
    } else {
        Some(after(sent, region, &scope).ok_or_else(bad_token)?)
    };
    let (_, found) = revision(q.db, region, &place.data_set, &place.revision)?;
    let limit = page_size(q.input);
    let (name, seq) = from.unzip();
    let mut statement = q.db.prepare(&format!(
        "SELECT {ASSET} FROM aws_dx_assets WHERE revision=?1 AND (?2 IS NULL OR name<?2 OR (name=?2 AND seq<?3)) ORDER BY name DESC,seq DESC LIMIT ?4"
    ))?;
    let mut assets = statement
        .query_map(params![found.arn, name, seq, limit as i64 + 1], Asset::scan)?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let more = assets.len() > limit;
    assets.truncate(limit);
    let items = assets
        .iter()
        .map(|asset| view(q, &place, asset))
        .collect::<Result<Vec<_>>>()?;
    let mut out = json!({"Assets": items});
    if let Some(last) = assets.last().filter(|_| more) {
        out["NextToken"] = json!(token(region, &scope, &last.name, last.seq));
    }
    reply(q, &out)
}
