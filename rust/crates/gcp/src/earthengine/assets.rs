//! The stored folders and images. The root folder has the empty path and no
//! row. The pixels of an image are its bands one after another, each in rows
//! from the top, in the type of the source and in little endian.
use super::{
    Answer, Call,
    document::{Document, asset_name, check_properties, decode, is_path, quote, read_properties},
    page_token,
};
use crate::{
    PROJECT,
    front::{Fault, Result, exhausted, exists, fault, first, missing, unserved, wrong},
    message::Kind,
    text,
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Map, Value as Json, json};

const MOST_ASSETS: i64 = 1000;
/// The bytes of all assets of the project, with their metadata.
const MOST_STORED: i64 = 32 << 20;

const FOLDER: &str = "FOLDER";
pub const IMAGE: &str = "IMAGE";

pub struct Asset {
    pub path: String,
    pub kind: String,
    updated: String,
    pub size: i64,
    pub document: Document,
}

impl Asset {
    /// An asset that is not stored yet.
    pub fn new(path: &str, kind: &str, document: Document) -> Self {
        Self {
            path: path.into(),
            kind: kind.into(),
            updated: String::new(),
            size: 0,
            document,
        }
    }
}

fn unknown(path: &str) -> Fault {
    missing(format!(
        "The asset {} does not exist in the project. The simulator has no public catalogue.",
        quote(path)
    ))
}

pub fn load(tx: &Transaction<'_>, path: &str) -> Result<Asset> {
    let mut asset = Asset::new(path, FOLDER, Document::default());
    if path.is_empty() {
        return Ok(asset);
    }
    let row = if is_path(path) {
        tx.query_row(
            "SELECT type, updated, size, document FROM gcp_earthengine_assets WHERE project=? AND path=?",
            [PROJECT.get(), path],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get::<_, String>(3)?)),
        )
        .optional()?
    } else {
        None
    };
    let document;
    (asset.kind, asset.updated, asset.size, document) = row.ok_or_else(|| unknown(path))?;
    asset.document = serde_json::from_str(&document)?;
    if asset.kind == IMAGE && asset.document.pixel_bytes().is_none() {
        return Err("the stored image is damaged".into());
    }
    Ok(asset)
}

pub fn pixels(tx: &Transaction<'_>, image: &Asset) -> Result<Vec<u8>> {
    let pixels: Vec<u8> = tx.query_row(
        "SELECT pixels FROM gcp_earthengine_assets WHERE project=? AND path=?",
        [PROJECT.get(), image.path.as_str()],
        |r| r.get(0),
    )?;
    if Some(pixels.len()) != image.document.pixel_bytes() {
        return Err("the stored pixels are damaged".into());
    }
    Ok(pixels)
}

/// Writes an asset within the quota of the project. Without pixels, those that
/// are stored stay.
pub fn save(
    tx: &Transaction<'_>,
    now: String,
    asset: &mut Asset,
    pixels: Option<&[u8]>,
) -> Result<()> {
    let text = asset.document.settle()?;
    asset.updated = now;
    let parent = parent(tx, &asset.path)?;
    let bytes = match pixels {
        Some(pixels) => pixels.len(),
        None => asset.document.pixel_bytes().unwrap_or(0),
    };
    asset.size = (bytes + text.len()) as i64;
    match pixels {
        Some(pixels) => tx.execute(
            "INSERT INTO gcp_earthengine_assets(project, path, parent, type, updated, size, document, pixels) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(project, path) DO UPDATE SET updated=excluded.updated, size=excluded.size, document=excluded.document, pixels=excluded.pixels",
            params![PROJECT.get(), asset.path, parent, asset.kind, asset.updated, asset.size, text, pixels],
        )?,
        None => tx.execute(
            "UPDATE gcp_earthengine_assets SET updated=?, size=?, document=? WHERE project=? AND path=?",
            params![asset.updated, asset.size, text, PROJECT.get(), asset.path],
        )?,
    };
    let (count, bytes) = usage(tx)?;
    if count > MOST_ASSETS || bytes > MOST_STORED {
        return Err(exhausted(format!(
            "The project may store {MOST_ASSETS} assets and {MOST_STORED} bytes in the simulator. Delete an asset first."
        )));
    }
    Ok(())
}

/// The folder of an asset, which must exist.
pub fn parent<'a>(tx: &Transaction<'_>, path: &'a str) -> Result<&'a str> {
    let parent = path.rsplit_once('/').map_or("", |(parent, _)| parent);
    if load(tx, parent)?.kind != FOLDER {
        return Err(wrong(format!(
            "The parent {} is not a folder.",
            quote(parent)
        )));
    }
    Ok(parent)
}

pub fn vacant(tx: &Transaction<'_>, path: &str) -> Result<()> {
    let taken: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_earthengine_assets WHERE project=? AND path=?)",
        [PROJECT.get(), path],
        |r| r.get(0),
    )?;
    if taken {
        return Err(exists(format!(
            "The asset {} already exists.",
            text::quote(&asset_name(path))
        )));
    }
    Ok(())
}

fn usage(tx: &Transaction<'_>) -> Result<(i64, i64)> {
    Ok(tx.query_row(
        "SELECT count(*), coalesce(sum(size), 0) FROM gcp_earthengine_assets WHERE project=?",
        [PROJECT.get()],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?)
}

/// An asset in the BASIC view.
fn basic(path: &str, kind: &str) -> Json {
    json!({"type": kind, "name": asset_name(path), "id": asset_name(path)})
}

fn resource(asset: &Asset) -> Json {
    let mut out = basic(&asset.path, &asset.kind);
    let document = &asset.document;
    for (name, value) in [
        ("updateTime", &asset.updated),
        ("startTime", &document.start),
        ("endTime", &document.end),
    ] {
        if !value.is_empty() {
            out[name] = value.as_str().into();
        }
    }
    if !document.properties.is_empty() {
        out["properties"] = document.properties.clone().into();
    }
    if let Some(bands) = document.describe_bands() {
        out["sizeBytes"] = asset.size.to_string().into();
        out["bands"] = bands;
    }
    out
}

pub fn create(call: &Call<'_>) -> Result<Answer> {
    let given = decode(call.body, "EarthEngineAsset", &[("type", Kind::Text)])?;
    let path = first(&call.query, "assetId");
    match given.get("type").and_then(Json::as_str) {
        Some(FOLDER) => {}
        Some(IMAGE) => {
            return Err(unserved(
                "An image asset is made with image:import, from a GeoTIFF object of Cloud Storage.",
            ));
        }
        _ => {
            return Err(unserved(
                "The simulator creates only assets of the type FOLDER with this method.",
            ));
        }
    }
    if call.query.contains_key("overwrite") && first(&call.query, "overwrite") != "false" {
        return Err(wrong(
            "overwrite applies to image assets, and this method of the simulator creates folders.",
        ));
    }
    if !is_path(path) {
        return Err(wrong(
            "assetId must have parts of 1 to 100 letters, digits, hyphens and underscores, separated by /, with at most 500 bytes.",
        ));
    }
    let mut asset = Asset::new(path, FOLDER, Document::default());
    call.transact(|tx| {
        vacant(tx, path)?;
        save(tx, call.now(), &mut asset, Some(&[]))
    })?;
    Ok(Answer::Json(resource(&asset)))
}

pub fn get(call: &Call<'_>) -> Result<Answer> {
    call.transact(|tx| {
        let mut out = resource(&load(tx, &call.path)?);
        if call.path.is_empty() {
            let (count, bytes) = usage(tx)?;
            out["quota"] = json!({
                "assetCount": count.to_string(), "maxAssets": MOST_ASSETS.to_string(),
                "sizeBytes": bytes.to_string(), "maxSizeBytes": MOST_STORED.to_string(),
            });
        }
        Ok(Answer::Json(out))
    })
}

/// Lists a folder. The API ignores a filter there and always answers in the
/// BASIC view.
pub fn list(call: &Call<'_>) -> Result<Answer> {
    if !matches!(
        first(&call.query, "view"),
        "" | "EARTH_ENGINE_ASSET_VIEW_UNSPECIFIED" | "FULL" | "BASIC"
    ) {
        return Err(wrong("view must be FULL or BASIC."));
    }
    let name = format!("assets {}", call.path);
    let (size, last) = call.page(&name, MOST_ASSETS as usize)?;
    call.transact(|tx| {
        if load(tx, &call.path)?.kind != FOLDER {
            return Err(wrong(
                "The asset is an image. Only a folder has assets to list.",
            ));
        }
        let mut found: Vec<(String, String)> = tx
            .prepare("SELECT path, type FROM gcp_earthengine_assets WHERE project=? AND parent=? AND path>? ORDER BY path LIMIT ?")?
            .query_map(params![PROJECT.get(), call.path, last, size as i64 + 1], |r| {
                Ok((r.get(0)?, r.get(1)?))
            })?
            .collect::<rusqlite::Result<_>>()?;
        let more = found.len() > size;
        found.truncate(size);
        let assets: Vec<Json> = found.iter().map(|(path, kind)| basic(path, kind)).collect();
        let mut out = json!({"assets": assets});
        if let Some((last, _)) = found.last().filter(|_| more) {
            out["nextPageToken"] = page_token(&name, last).into();
        }
        Ok(Answer::Json(out))
    })
}

/// The paths of a FieldMask. REST clients send them as one text; the official
/// Python client sends an object with the member paths.
fn field_mask(raw: &str) -> std::result::Result<Vec<String>, String> {
    if let Ok(mask) = serde_json::from_str::<Option<String>>(raw) {
        let mut quoted = false;
        return Ok(mask
            .unwrap_or_default()
            .split(|c| {
                quoted ^= c == '"';
                c == ',' && !quoted
            })
            .filter(|path| !path.is_empty())
            .map(Into::into)
            .collect());
    }
    let paths = || {
        let members = text::object(raw.as_bytes())?;
        let mut paths = None;
        for (name, value) in members {
            if !text::same_name(&name, "paths") {
                return None;
            }
            let list: Option<Vec<Option<String>>> = serde_json::from_str(value.get()).ok()?;
            paths = list;
        }
        let paths = paths.unwrap_or_default().into_iter();
        Some(paths.map(Option::unwrap_or_default).collect())
    };
    paths().ok_or_else(|| "updateMask must be a text of paths separated by commas.".into())
}

pub fn patch(call: &Call<'_>) -> Result<Answer> {
    let given = decode(
        call.body,
        "UpdateAssetRequest",
        &[
            (
                "asset",
                Kind::Object(&[
                    ("startTime", Kind::Text),
                    ("endTime", Kind::Text),
                    // As the guide of the Python client writes them.
                    ("start_time", Kind::Text),
                    ("end_time", Kind::Text),
                    ("properties", Kind::Raw(check_properties)),
                ]),
            ),
            ("updateMask", Kind::Raw(|raw| field_mask(raw).map(|_| ()))),
        ],
    )?;
    let empty = Map::new();
    let changes = given
        .get("asset")
        .and_then(Json::as_object)
        .unwrap_or(&empty);
    let text = |name: &str| changes.get(name).and_then(Json::as_str);
    let time = |names: [&str; 2]| -> String {
        let mut given = names.into_iter().filter_map(text);
        given.find(|t| !t.is_empty()).unwrap_or_default().into()
    };
    let properties = text("properties").and_then(|raw| read_properties(raw).ok());
    let properties = properties.unwrap_or_default();
    let mask = given.get("updateMask").and_then(Json::as_str);
    let mut mask = mask
        .and_then(|raw| field_mask(raw).ok())
        .unwrap_or_default();
    if mask.is_empty() {
        mask = ["startTime", "endTime", "properties"]
            .map(Into::into)
            .into();
    }
    let asset = call.transact(|tx| {
        let mut asset = load(tx, &call.path)?;
        if call.path.is_empty() {
            return Err(wrong("The root folder cannot be changed."));
        }
        let document = &mut asset.document;
        for path in &mask {
            match path.as_str() {
                "startTime" | "start_time" => document.start = time(["startTime", "start_time"]),
                "endTime" | "end_time" => document.end = time(["endTime", "end_time"]),
                "properties" => document.properties = properties.clone(),
                path => {
                    let key = path.strip_prefix("properties.").filter(|key| !key.is_empty());
                    let key = key.ok_or_else(|| {
                        wrong(format!(
                            "updateMask can name startTime, endTime, properties and properties.NAME, not {}.",
                            quote(path)
                        ))
                    })?;
                    let bare = key.strip_prefix('"').and_then(|key| key.strip_suffix('"'));
                    let key = bare.unwrap_or(key);
                    // Without a value, the property is deleted.
                    let value = properties.get(key).cloned().unwrap_or_default();
                    document.properties.insert(key.into(), value);
                }
            }
        }
        save(tx, call.now(), &mut asset, None)?;
        Ok(asset)
    })?;
    Ok(Answer::Json(resource(&asset)))
}

pub fn delete(call: &Call<'_>) -> Result<Answer> {
    call.transact(|tx| {
        if call.path.is_empty() {
            return Err(wrong("The root folder cannot be deleted."));
        }
        let parent: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM gcp_earthengine_assets WHERE project=? AND parent=?)",
            [PROJECT.get(), &call.path],
            |r| r.get(0),
        )?;
        if parent {
            return Err(fault(
                400,
                "FAILED_PRECONDITION",
                "The folder is not empty. Delete its assets first.",
            ));
        }
        let changed = tx.execute(
            "DELETE FROM gcp_earthengine_assets WHERE project=? AND path=?",
            [PROJECT.get(), &call.path],
        )?;
        if changed != 1 {
            return Err(unknown(&call.path));
        }
        Ok(Answer::Json(json!({})))
    })
}
