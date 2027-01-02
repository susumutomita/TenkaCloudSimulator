//! Lazy OpenAPI documents. Cache only names supplied by the compiled catalogs.
use serde_json::Value;
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex, OnceLock},
};

#[cfg(feature = "aws")]
mod aws;
#[cfg(feature = "azure")]
mod azure;
#[cfg(feature = "azure")]
mod azure_data;
#[cfg(feature = "gcp")]
mod gcp;
#[cfg(feature = "partners")]
mod partners;

pub(crate) fn files(folder: &str) -> Option<&'static [&'static str]> {
    match folder {
        #[cfg(feature = "aws")]
        "catalog" => Some(aws::FILES),
        #[cfg(feature = "gcp")]
        "gcp-catalog" => Some(gcp::FILES),
        #[cfg(feature = "partners")]
        "rosa" => Some(&["index.json", "rosa.json"]),
        #[cfg(feature = "partners")]
        "vmware-cloud" => Some(&["index.json", "vmware-cloud.json"]),
        #[cfg(feature = "azure")]
        "azure-catalog" => Some(azure::FILES),
        #[cfg(feature = "azure")]
        "azure-data" => Some(&[
            "azure-appconfig.json",
            "azure-keyvault.json",
            "azure-table.json",
            "index.json",
        ]),
        _ => None,
    }
}

pub(crate) fn document(name: &str) -> Option<Value> {
    match name.split_once('/')? {
        #[cfg(feature = "aws")]
        ("catalog", file) => aws::document(file),
        #[cfg(feature = "gcp")]
        ("gcp-catalog", _) => gcp::document(name),
        #[cfg(feature = "partners")]
        ("rosa" | "vmware-cloud", _) => partners::document(name),
        #[cfg(feature = "azure")]
        ("azure-catalog", _) => azure::document(name),
        #[cfg(feature = "azure")]
        ("azure-data" | "azure-queue", _) => azure_data::document(name),
        _ => None,
    }
}

pub(crate) fn render(name: &str) -> Option<Arc<[u8]>> {
    let (folder, file) = name.split_once('/')?;
    files(folder)?.binary_search(&file).ok()?;
    type Cache = Mutex<BTreeMap<String, Arc<[u8]>>>;
    static DOCUMENTS: OnceLock<Cache> = OnceLock::new();
    let cache = DOCUMENTS.get_or_init(Mutex::default);
    if let Some(bytes) = cache.lock().unwrap_or_else(|e| e.into_inner()).get(name) {
        return Some(bytes.clone());
    }
    let bytes: Arc<[u8]> = encode(&document(name)?, true).into();
    cache
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .insert(name.into(), bytes.clone());
    Some(bytes)
}

// Match encoding/json's one-space indentation, string escaping and map key
// order even when a Cargo consumer enables serde_json's preserve_order feature.
// Source identity is a Go struct and follows declaration order instead.
pub(crate) fn encode(value: &Value, pretty: bool) -> Vec<u8> {
    fn line(out: &mut Vec<u8>, level: usize, pretty: bool) {
        if pretty {
            out.push(b'\n');
            out.resize(out.len() + level, b' ');
        }
    }
    fn write(out: &mut Vec<u8>, value: &Value, level: usize, pretty: bool, source: bool) {
        match value {
            Value::Array(items) => {
                out.push(b'[');
                for (i, item) in items.iter().enumerate() {
                    if i > 0 {
                        out.push(b',')
                    }
                    line(out, level + 1, pretty);
                    write(out, item, level + 1, pretty, false);
                }
                if !items.is_empty() {
                    line(out, level, pretty)
                }
                out.push(b']');
            }
            Value::Object(obj) => {
                out.push(b'{');
                let mut fields: Vec<_> = obj.iter().collect();
                fields.sort_unstable_by_key(|(name, _)| name.as_str());
                if source {
                    const FIELDS: [&str; 9] = [
                        "repository",
                        "commit",
                        "package",
                        "version",
                        "file",
                        "sha256",
                        "license",
                        "revision",
                        "files",
                    ];
                    fields.sort_by_key(|(name, _)| {
                        FIELDS
                            .iter()
                            .position(|f| f == name)
                            .unwrap_or(FIELDS.len())
                    });
                }
                for (i, (name, v)) in fields.into_iter().enumerate() {
                    if i > 0 {
                        out.push(b',')
                    }
                    line(out, level + 1, pretty);
                    serde_json::to_writer(&mut *out, name).unwrap();
                    out.extend_from_slice(if pretty { b": " } else { b":" });
                    write(out, v, level + 1, pretty, name == "x-simulator-source");
                }
                if !obj.is_empty() {
                    line(out, level, pretty)
                }
                out.push(b'}');
            }
            Value::Number(n) if n.is_f64() && (1e-6..1e21).contains(&n.as_f64().unwrap().abs()) => {
                out.extend_from_slice(n.as_f64().unwrap().to_string().as_bytes())
            }
            _ => serde_json::to_writer(out, value).unwrap(),
        }
    }
    let mut out = vec![];
    write(&mut out, value, 0, pretty, false);
    out.push(b'\n');
    String::from_utf8(out)
        .unwrap()
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029")
        .into_bytes()
}

pub(crate) fn catalog(path: &str) -> Option<fn() -> Vec<u8>> {
    match path {
        #[cfg(feature = "aws")]
        "/_simulator/v1/catalog/aws" => Some(aws::descriptors),
        #[cfg(feature = "azure")]
        "/_simulator/v1/catalog/azure" => Some(azure::descriptors),
        #[cfg(feature = "gcp")]
        "/_simulator/v1/catalog/gcp" => Some(gcp::descriptors),
        _ => None,
    }
}
