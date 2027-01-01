//! Imports of images from the Cloud Storage of the project, and their
//! operations. An operation has ended when the import answers. A file that
//! cannot be used makes it fail; a request that cannot be met makes none.
use super::{
    Answer, Call,
    assets::{self, Asset, IMAGE},
    geotiff::MOST_OBJECT,
    manifest::Manifest,
    page_token,
};
use crate::{
    PROJECT,
    front::{Fault, Result, exists, missing, wrong},
    rest,
    retention::History,
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value as Json, json};
use tenka_sim_rules::gcp::ENVIRONMENT;

/// The newest operations are kept.
const KEPT: usize = 100;

pub fn import(call: &Call<'_>) -> Result<Answer> {
    let mut manifest = Manifest::read(call.body)?;
    // The destination is checked before the object is read, and again with the
    // write, because other requests are served in between.
    call.transact(|tx| free(tx, &manifest))?;
    let began = call.now();
    let object = call.transact(|tx| object(tx, &manifest))?;
    let read = object.and_then(|data| manifest.ingest(&data));
    let name = format!("projects/{PROJECT}/operations/{}", random_id(call)?);
    let mut metadata = json!({
        "@type": "type.googleapis.com/google.earthengine.v1.OperationMetadata",
        "type": "INGEST_IMAGE", "attempt": 1, "priority": 100,
        "description": manifest.description, "createTime": began, "startTime": began,
    });
    let mut operation = json!({"name": name, "done": true});
    match &read {
        Ok((_, said)) => {
            metadata["state"] = "SUCCEEDED".into();
            metadata["progress"] = 1.into();
            metadata["stages"] = json!([{
                "displayName": "Read the source", "description": said,
                "completeWorkUnits": 1, "totalWorkUnits": "1",
            }]);
            operation["response"] = json!({"@type": "type.googleapis.com/google.protobuf.Empty"});
        }
        Err(why) => {
            metadata["state"] = "FAILED".into();
            metadata["progress"] = 0.into();
            operation["error"] = json!({"code": 3, "message": why});
        }
    }
    call.transact(|tx| {
        free(tx, &manifest)?;
        if let Ok((pixels, _)) = &read {
            let document = std::mem::take(&mut manifest.document);
            let mut asset = Asset::new(&manifest.path, IMAGE, document);
            assets::save(tx, call.now(), &mut asset, Some(pixels))?;
        }
        metadata["updateTime"] = call.now().into();
        metadata["endTime"] = call.now().into();
        operation["metadata"] = metadata;
        let id = name.rsplit('/').next().unwrap_or_default();
        tx.execute(
            "INSERT INTO gcp_earthengine_operations(project, id, request, document) VALUES(?,?,?,?)",
            [PROJECT.get(), id, &manifest.request_id, &rest::go_json(&operation)?],
        )?;
        History::EarthEngine.newest(tx, PROJECT.get(), KEPT as u32)?;
        Ok(Answer::Json(operation))
    })
}

/// 26 letters and digits, as Go's rand.Text makes them.
fn random_id(call: &Call<'_>) -> Result<String> {
    let mut random = [0; 26];
    call.host.random(&mut random)?;
    let letter = |b: &u8| char::from(b"ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"[usize::from(b % 32)]);
    Ok(random.iter().map(letter).collect())
}

/// Checks that an import may write its asset.
fn free(tx: &Transaction<'_>, manifest: &Manifest) -> Result<()> {
    if !manifest.request_id.is_empty() {
        let used: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM gcp_earthengine_operations WHERE project=? AND request=?)",
            [PROJECT.get(), &manifest.request_id],
            |r| r.get(0),
        )?;
        if used {
            return Err(exists(
                "An operation with this requestId already exists. List the operations to find it.",
            ));
        }
    }
    if !manifest.overwrite {
        assets::vacant(tx, &manifest.path)?;
    }
    match assets::load(tx, &manifest.path) {
        Ok(asset) if asset.kind == IMAGE => Ok(()),
        Ok(_) => Err(wrong(
            "The asset is a folder. overwrite replaces only an image.",
        )),
        Err(Fault::Refused(refusal)) if refusal.code == 404 => {
            assets::parent(tx, &manifest.path).map(|_| ())
        }
        Err(other) => Err(other),
    }
}

/// The bytes of the source, or why there are none.
fn object(
    tx: &Transaction<'_>,
    manifest: &Manifest,
) -> Result<std::result::Result<Vec<u8>, String>> {
    let (bucket, name) = manifest.source();
    let size: Option<i64> = tx
        .query_row(
            "SELECT length(o.data) FROM gcp_storage_buckets b JOIN gcp_storage_objects o ON o.environment=b.environment AND o.bucket=b.name WHERE b.environment=? AND b.name=? AND b.project=? AND o.name=?",
            [ENVIRONMENT, bucket, PROJECT.get(), name],
            |r| r.get(0),
        )
        .optional()?;
    let Some(size) = size else {
        return Ok(Err(manifest.no_object()));
    };
    if size > MOST_OBJECT as i64 {
        return Ok(Err(manifest.large_object()));
    }
    Ok(Ok(tx.query_row(
        "SELECT data FROM gcp_storage_objects WHERE environment=? AND bucket=? AND name=?",
        [ENVIRONMENT, bucket, name],
        |r| r.get(0),
    )?))
}

pub fn get(call: &Call<'_>) -> Result<Answer> {
    let text: Option<String> = call.transact(|tx| {
        Ok(tx
            .query_row(
                "SELECT CAST(document AS TEXT) FROM gcp_earthengine_operations WHERE project=? AND id=?",
                [PROJECT.get(), &call.path],
                |r| r.get(0),
            )
            .optional()?)
    })?;
    let text = text.ok_or_else(|| {
        missing(format!(
            "The operation does not exist. The simulator keeps the newest {KEPT}."
        ))
    })?;
    Ok(Answer::Json(serde_json::from_str(&text)?))
}

pub fn list(call: &Call<'_>) -> Result<Answer> {
    const LIST: &str = "operations";
    let (size, last) = call.page(LIST, KEPT)?;
    let before: i64 = if last.is_empty() {
        i64::MAX
    } else {
        last.parse()
            .map_err(|_| wrong("The page token is not one of this list."))?
    };
    let mut found: Vec<(i64, String)> = call.transact(|tx| {
        Ok(tx
            .prepare("SELECT seq, CAST(document AS TEXT) FROM gcp_earthengine_operations WHERE seq<? AND project=? ORDER BY seq DESC LIMIT ?")?
            .query_map(params![before, PROJECT.get(), size as i64 + 1], |r| {
                Ok((r.get(0)?, r.get(1)?))
            })?
            .collect::<rusqlite::Result<_>>()?)
    })?;
    let more = found.len() > size;
    found.truncate(size);
    let operations: serde_json::Result<Vec<Json>> = found
        .iter()
        .map(|(_, text)| serde_json::from_str(text))
        .collect();
    let mut out = json!({"operations": operations?});
    if let Some((seq, _)) = found.last().filter(|_| more) {
        out["nextPageToken"] = page_token(LIST, &seq.to_string()).into();
    }
    Ok(Answer::Json(out))
}
