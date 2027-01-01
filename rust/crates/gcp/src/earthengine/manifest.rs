//! ImportImageRequest, and what an import makes of a file.
use super::{
    document::{
        Document, Missing, StoredBand, asset_name, check_properties, clip, decode, is_name,
        is_path, read_properties,
    },
    geotiff::{self, MOST_BANDS, MOST_OBJECT},
};
use crate::{
    front::{Result, wrong},
    message::{Fields, Kind},
};
use serde_json::{Map, Value as Json, value::RawValue};
use std::collections::BTreeSet;

const MOST_MISSING: usize = 16;

const MISSING: Kind = Kind::Object(&[("values", Kind::Raw(|raw| gaps(raw).map(|_| ())))]);
const MANIFEST: Fields = &[
    ("name", Kind::Text),
    (
        "tilesets",
        Kind::List(&Kind::Object(&[
            ("id", Kind::Text),
            (
                "sources",
                Kind::List(&Kind::Object(&[("uris", Kind::List(&Kind::Text))])),
            ),
        ])),
    ),
    (
        "bands",
        Kind::List(&Kind::Object(&[
            ("id", Kind::Text),
            ("tilesetId", Kind::Text),
            ("tilesetBandIndex", Kind::Int32),
            ("missingData", MISSING),
        ])),
    ),
    ("missingData", MISSING),
    ("properties", Kind::Raw(check_properties)),
    ("startTime", Kind::Text),
    ("endTime", Kind::Text),
];
const REQUEST: Fields = &[
    ("requestId", Kind::Text),
    ("description", Kind::Text),
    ("overwrite", Kind::Flag),
    ("imageManifest", Kind::Object(MANIFEST)),
];

/// The values that mark missing data.
fn gaps(raw: &str) -> std::result::Result<Vec<Missing>, String> {
    let one = |raw: &&RawValue| match raw.get() {
        "\"NaN\"" => Some(Missing(f64::NAN)),
        text => serde_json::from_str(text).ok().map(Missing),
    };
    serde_json::from_str::<Option<Vec<&RawValue>>>(raw)
        .ok()
        .and_then(|list| list.unwrap_or_default().iter().map(one).collect())
        .filter(|list: &Vec<_>| list.len() <= MOST_MISSING)
        .ok_or_else(|| {
            format!(
                "missingData.values must be a list of at most {MOST_MISSING} numbers or \"NaN\"."
            )
        })
}

struct Choice {
    id: String,
    index: usize,
    missing: Option<Vec<Missing>>,
}

pub struct Manifest {
    pub request_id: String,
    pub overwrite: bool,
    pub description: String,
    /// The path of the asset.
    pub path: String,
    uri: String,
    bands: Vec<Choice>,
    missing: Option<Vec<Missing>>,
    /// Of the asset, without what only the file tells.
    pub document: Document,
}

fn text<'a>(given: &'a Map<String, Json>, name: &str) -> &'a str {
    given.get(name).and_then(Json::as_str).unwrap_or_default()
}

fn list<'a>(given: &'a Json, name: &str) -> &'a [Json] {
    given[name].as_array().map_or(&[], Vec::as_slice)
}

fn missing(given: &Map<String, Json>) -> Option<Vec<Missing>> {
    let given = given.get("missingData")?;
    gaps(given["values"].as_str().unwrap_or("null")).ok()
}

impl Manifest {
    pub fn read(body: &[u8]) -> Result<Self> {
        let given = decode(body, "ImportImageRequest", REQUEST)?;
        let empty = Map::new();
        let manifest = given
            .get("imageManifest")
            .and_then(Json::as_object)
            .unwrap_or(&empty);
        let name = text(manifest, "name");
        let path = name
            .strip_prefix(asset_name("").as_str())
            .filter(|path| is_path(path))
            .ok_or_else(|| {
                wrong(format!(
                    "imageManifest.name must be {} and parts of 1 to 100 letters, digits, hyphens and underscores, separated by /.",
                    asset_name("")
                ))
            })?;
        let (request_id, said) = (text(&given, "requestId"), text(&given, "description"));
        let dashed = |b: u8| b.is_ascii_alphanumeric() || b == b'-';
        if request_id.len() > 60 || !request_id.bytes().all(dashed) || said.len() > 1000 {
            return Err(wrong(
                "requestId has at most 60 letters, digits and hyphens, and description at most 1000 bytes.",
            ));
        }
        let only = || {
            let [set] = manifest.get("tilesets")?.as_array()?.as_slice() else {
                return None;
            };
            let [source] = list(set, "sources") else {
                return None;
            };
            let [uri] = list(source, "uris") else {
                return None;
            };
            Some((set["id"].as_str().unwrap_or_default(), uri.as_str()?))
        };
        let (tileset, uri) = only().ok_or_else(|| {
            wrong("The simulator reads one tileset with one source and one URI. It makes no mosaic and reads no sidecar files.")
        })?;
        let parts = uri
            .strip_prefix("gs://")
            .and_then(|rest| rest.split_once('/'));
        if !parts.is_some_and(|(bucket, object)| {
            !bucket.is_empty() && !object.is_empty() && !object.contains('\n')
        }) {
            return Err(wrong("The URI of the source must be gs://BUCKET/OBJECT."));
        }
        let mut seen = BTreeSet::new();
        let mut bands = vec![];
        let given_bands = manifest.get("bands").and_then(Json::as_array);
        for (i, band) in given_bands.into_iter().flatten().enumerate() {
            let band = band.as_object().unwrap_or(&empty);
            let id = text(band, "id");
            let index = band.get("tilesetBandIndex").and_then(Json::as_i64);
            let index = usize::try_from(index.unwrap_or(0)).ok();
            let index = index.filter(|_| {
                is_name(id)
                    && seen.insert(id)
                    && text(band, "tilesetId") == tileset
                    && i < MOST_BANDS
            });
            bands.push(Choice {
                id: id.into(),
                index: index.ok_or_else(|| {
                    wrong(format!(
                        "imageManifest.bands[{i}] needs an id of its own of 1 to 100 letters, digits, hyphens and underscores, the tilesetId of the tileset and a tilesetBandIndex. An image has at most {MOST_BANDS} bands."
                    ))
                })?,
                missing: missing(band),
            });
        }
        let properties = text(manifest, "properties");
        let mut document = Document {
            start: text(manifest, "startTime").into(),
            end: text(manifest, "endTime").into(),
            properties: read_properties(properties).unwrap_or_default(),
            ..Default::default()
        };
        document.settle()?;
        Ok(Self {
            request_id: request_id.into(),
            overwrite: given.get("overwrite") == Some(&Json::Bool(true)),
            description: if said.is_empty() {
                format!("Ingest image: \"{name}\"")
            } else {
                said.into()
            },
            path: path.into(),
            uri: uri.into(),
            bands,
            missing: missing(manifest),
            document,
        })
    }

    /// The bucket and the name of the object.
    pub fn source(&self) -> (&str, &str) {
        let rest = self.uri.strip_prefix("gs://").unwrap_or_default();
        rest.split_once('/').unwrap_or_default()
    }

    pub fn no_object(&self) -> String {
        format!(
            "The object {} does not exist in the Cloud Storage of the project.",
            clip(&self.uri)
        )
    }

    pub fn large_object(&self) -> String {
        format!(
            "The object {} is larger than {MOST_OBJECT} bytes.",
            clip(&self.uri)
        )
    }

    /// Completes the document from the bytes of the object. The answer is the
    /// pixels to store and what was read, or why the file cannot be used.
    pub fn ingest(&mut self, data: &[u8]) -> std::result::Result<(Vec<u8>, String), String> {
        let uri = clip(&self.uri);
        let source = geotiff::read(data)
            .map_err(|why| format!("The simulator cannot read {uri}: {why}."))?;
        let common = self.missing.as_ref().unwrap_or(&source.nodata);
        let mut indices = vec![];
        for band in &self.bands {
            if band.index >= source.bands {
                return Err(format!(
                    "The band {} reads the band at index {}, and {uri} has {} bands.",
                    band.id, band.index, source.bands
                ));
            }
            indices.push(band.index);
            self.document.bands.push(StoredBand {
                id: band.id.clone(),
                missing: band.missing.as_ref().unwrap_or(common).clone(),
            });
        }
        if indices.is_empty() {
            for index in 0..source.bands {
                indices.push(index);
                self.document.bands.push(StoredBand {
                    id: format!("b{}", index + 1),
                    missing: common.clone(),
                });
            }
        }
        let total = source.grid.cells() * source.sample.size * indices.len();
        if total > MOST_OBJECT {
            return Err(format!(
                "The bands take {total} bytes, more than {MOST_OBJECT}."
            ));
        }
        let mut pixels = Vec::with_capacity(total);
        for (index, band) in indices.iter().zip(&self.document.bands) {
            let band = source
                .band(*index, &band.missing)
                .map_err(|why| format!("The simulator cannot use {uri}: {why}."))?;
            pixels.extend_from_slice(band);
        }
        let said = format!(
            "{} bytes of {}: a GeoTIFF of {} by {} pixels, {} bands of the type {}, {}. Stored are {} bands.",
            data.len(),
            self.uri,
            source.grid.width,
            source.grid.height,
            source.bands,
            source.sample.name,
            source.grid,
            indices.len()
        );
        self.document.kind = source.sample.name.into();
        self.document.grid = Some(source.grid);
        Ok((pixels, said))
    }
}
