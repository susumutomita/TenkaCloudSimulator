//! As in the Go loader, reject ambiguous input across the entire document
//! before decoding into a concrete schema. Preserve member order and i64s.
use super::{Clock, Layout, RuntimeFile};
use crate::bundle::Manifest;
use anyhow::{Result, bail, ensure};
use serde::de::{Deserialize, Deserializer, MapAccess, Visitor};
use serde_json::value::RawValue;
use std::{borrow::Cow, collections::BTreeSet, fmt};

struct Members<'a>(Vec<(String, &'a RawValue)>);

impl<'de> Deserialize<'de> for Members<'de> {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct Object;
        impl<'de> Visitor<'de> for Object {
            type Value = Members<'de>;
            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("runtime object")
            }
            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
                let mut members = Vec::new();
                while let Some(member) = map.next_entry()? {
                    members.push(member);
                }
                Ok(Members(members))
            }
        }
        d.deserialize_map(Object)
    }
}

fn walk(value: &RawValue, depth: usize) -> Result<()> {
    ensure!(depth <= 8, "runtime JSON depth");
    let raw = value.get();
    if raw.starts_with('{') {
        let Members(entries) = serde_json::from_str(raw)?;
        let mut seen = BTreeSet::new();
        for (key, value) in entries {
            // strings.ToLower uses one rune per input rune.
            let lower: String = key
                .chars()
                .map(|c| c.to_lowercase().next().unwrap_or(c))
                .collect();
            ensure!(seen.insert(lower), "duplicate runtime key");
            walk(value, depth + 1)?;
        }
    } else if raw.starts_with('[') {
        for item in serde_json::from_str::<Vec<&RawValue>>(raw)? {
            walk(item, depth + 1)?;
        }
    } else if matches!(raw.as_bytes().first(), Some(b'-' | b'0'..=b'9')) {
        // Decoder.Token checks numeric range before typed decode.
        serde_json::from_str::<f64>(raw)?;
    }
    Ok(())
}

/// Structural pass shared with other local operator documents. The caller
/// must still reject unknown fields when decoding the selected schema.
pub fn strict_runtime_document(raw: &[u8]) -> Result<Cow<'_, [u8]>> {
    ensure!(std::str::from_utf8(raw).is_ok(), "invalid runtime UTF-8");
    let Some(normal) = tenka_sim_wire::local::local_unicode(raw) else {
        bail!("invalid runtime JSON")
    };
    let mut decoder = serde_json::Deserializer::from_slice(&normal);
    let root = <&RawValue>::deserialize(&mut decoder)?;
    walk(root, 0)?;
    ensure!(decoder.end().is_ok(), "trailing runtime JSON");
    Ok(normal)
}

pub fn strict_manifest(raw: &[u8]) -> Result<Manifest> {
    let bytes = strict_runtime_document(raw)?;
    Ok(serde_json::from_slice::<Option<Manifest>>(&bytes)?.unwrap_or_default())
}

// encoding/json prefers exact names, then matches ASCII tags using Unicode
// simple folding. Long S and Kelvin sign can also fold into ASCII.
pub(super) fn field(name: &str) -> String {
    name.replace('ſ', "s")
        .replace('K', "k")
        .to_ascii_lowercase()
}
fn unknown(key: &str) -> anyhow::Error {
    anyhow::anyhow!("json: unknown field {key:?}")
}

pub(super) fn members(raw: &str) -> Result<Vec<(String, &RawValue)>> {
    if raw == "null" {
        return Ok(Vec::new());
    }
    Ok(serde_json::from_str::<Members>(raw)?.0)
}

pub(super) fn scalar<'a, T: Deserialize<'a>>(raw: &'a RawValue, target: &mut T) -> Result<()> {
    if let Some(value) = serde_json::from_str(raw.get())? {
        *target = value
    }
    Ok(())
}

// Preserve the exact integral token, including -0, which Go accepts as
// zero. A floating-point round trip would also lose large millisecond values.
pub(super) fn integer(raw: &RawValue, target: &mut i64) -> Result<()> {
    if raw.get() != "null" {
        *target = raw.get().parse()?;
    }
    Ok(())
}

fn layout(raw: &RawValue, layout: &mut Layout) -> Result<()> {
    for (name, value) in members(raw.get())? {
        let target = match field(&name).as_str() {
            "emulator" => &mut layout.emulator,
            "firmware" => &mut layout.firmware,
            "basedisk" => &mut layout.base_disk,
            _ => return Err(unknown(&name)),
        };
        scalar(value, target)?;
    }
    Ok(())
}

fn clock(raw: &RawValue, clock: &mut Clock) -> Result<()> {
    for (name, value) in members(raw.get())? {
        match field(&name).as_str() {
            "domain" => scalar(value, &mut clock.domain)?,
            "validfromms" => integer(value, &mut clock.valid_from_ms)?,
            "validuntilms" => integer(value, &mut clock.valid_until_ms)?,
            _ => return Err(unknown(&name)),
        }
    }
    Ok(())
}

pub(super) fn runtime(raw: &[u8]) -> Result<RuntimeFile> {
    let bytes = strict_runtime_document(raw)?;
    let mut cfg = RuntimeFile {
        bundle_manifest: String::new(),
        bundle_archive: String::new(),
        manifest_sha256: String::new(),
        session_image_sha256: String::new(),
        runtime_directory: String::new(),
        layout: Layout {
            emulator: String::new(),
            firmware: String::new(),
            base_disk: String::new(),
        },
        image_ids: Vec::new(),
        lifetime_until_ms: 0,
        clock: Clock::default(),
    };
    let raw = serde_json::from_slice::<&RawValue>(&bytes)?;
    for (name, value) in members(raw.get())? {
        match field(&name).as_str() {
            "bundlemanifest" => scalar(value, &mut cfg.bundle_manifest)?,
            "bundlearchive" => scalar(value, &mut cfg.bundle_archive)?,
            "manifestsha256" => scalar(value, &mut cfg.manifest_sha256)?,
            "sessionimagesha256" => scalar(value, &mut cfg.session_image_sha256)?,
            "runtimedirectory" => scalar(value, &mut cfg.runtime_directory)?,
            "layout" => layout(value, &mut cfg.layout)?,
            "imageids" => {
                let values: Option<Vec<Option<String>>> = serde_json::from_str(value.get())?;
                let values = values.unwrap_or_default();
                cfg.image_ids.resize(values.len(), String::new());
                for (target, id) in cfg.image_ids.iter_mut().zip(values) {
                    if let Some(v) = id {
                        *target = v;
                    }
                }
            }
            "lifetimeuntilms" => integer(value, &mut cfg.lifetime_until_ms)?,
            "clock" => clock(value, &mut cfg.clock)?,
            _ => return Err(unknown(&name)),
        }
    }
    Ok(cfg)
}
