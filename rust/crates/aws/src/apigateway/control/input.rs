// SPDX-License-Identifier: MIT
// Historical notice retained for earlier, replaced Kumo adaptations:
// Copyright (c) 2025 sivchari
// Original permission and historical provenance: third_party/KUMO-LICENSE.txt
// and the corresponding third_party/kumo-*.json record.
//! Each operation accepts an exact set of top-level keys. Decode duplicate
//! occurrences in order, including failures hidden by a later field.
use super::{Error, Result, bad};
use crate::shared::wire::{Fields, normalize};
use serde::de::DeserializeOwned;
use std::collections::BTreeMap;
pub(super) const OVERSIZED: &str = "REST API request exceeds128KiB.";

pub(super) fn query(raw: &str, list: bool) -> Result<(usize, String)> {
    if !crate::shared::query::valid_form(raw.as_bytes()) {
        return Err(bad("Malformed REST API query string."));
    }
    let mut fields = BTreeMap::new();
    for (k, v) in form_urlencoded::parse(raw.as_bytes()) {
        if fields.insert(k, v).is_some() {
            return Err(bad("Duplicate REST API query fields are unsupported."));
        }
    }
    let mut limit = 25;
    let mut position = String::new();
    for (k, v) in &fields {
        match k.as_ref() {
            "limit" => {
                limit = v
                    .parse::<usize>()
                    .ok()
                    .filter(|n| (1..=500).contains(n))
                    .ok_or_else(|| bad("Use a limit between1and500."))?
            }
            "position" => position = v.to_string(),
            _ => return Err(bad("Unsupported REST API query field.")),
        }
    }
    if !list && !fields.is_empty() {
        return Err(bad(
            "Pagination is only valid on supported list operations.",
        ));
    }
    Ok((limit, position))
}

#[derive(Default)]
pub(super) struct Form {
    values: BTreeMap<String, String>,
    pub types: Vec<String>,
    pub strings: BTreeMap<String, String>,
    pub parameters: BTreeMap<String, bool>,
    pub key_required: bool,
}

impl Form {
    pub fn get(&self, key: &str) -> &str {
        self.values.get(key).map_or("", String::as_str)
    }
}

fn invalid() -> Error {
    bad("Use the documented case-sensitive local REST API request fields.")
}
fn merge<T: DeserializeOwned + Default>(map: &mut BTreeMap<String, T>, raw: &str) -> Result<()> {
    if raw == "null" {
        map.clear();
        return Ok(());
    }
    let Fields(fields) = serde_json::from_str(raw).map_err(|_| invalid())?;
    for (name, value) in fields {
        let v = serde_json::from_str::<Option<T>>(value.get()).map_err(|_| invalid())?;
        map.insert(name, v.unwrap_or_default());
    }
    Ok(())
}

fn endpoint(types: &mut Vec<String>, raw: &str) -> Result<()> {
    if raw == "null" {
        return Ok(());
    }
    let Fields(fields) = serde_json::from_str(raw).map_err(|_| invalid())?;
    for (name, value) in fields {
        if !name.replace('ſ', "s").eq_ignore_ascii_case("types") {
            return Err(invalid());
        }
        let items = serde_json::from_str::<Option<Vec<Option<String>>>>(value.get())
            .map_err(|_| invalid())?
            .unwrap_or_default();
        // A null decoded into an existing string leaves its value unchanged.
        types.resize(items.len(), String::new());
        for (slot, value) in types.iter_mut().zip(items) {
            if let Some(value) = value {
                *slot = value;
            }
        }
    }
    Ok(())
}
pub(super) fn decode(body: &[u8], allowed: &[&str]) -> Result<Form> {
    if body.len() > 128 << 10 {
        return Err(bad(OVERSIZED));
    }
    std::str::from_utf8(body).map_err(|_| invalid())?;
    let bytes = normalize(body);
    let Fields(fields) = serde_json::from_slice(&bytes).map_err(|_| invalid())?;
    let mut form = Form::default();
    for (name, value) in fields {
        if !allowed.contains(&name.as_str()) {
            return Err(invalid());
        }
        let raw = value.get();
        match name.as_str() {
            "tags" | "variables" => merge(&mut form.strings, raw)?,
            "requestParameters" => merge(&mut form.parameters, raw)?,
            "endpointConfiguration" => endpoint(&mut form.types, raw)?,
            _ if raw == "null" => {}
            "apiKeyRequired" => {
                form.key_required = serde_json::from_str(raw).map_err(|_| invalid())?
            }
            _ => {
                form.values
                    .insert(name, serde_json::from_str(raw).map_err(|_| invalid())?);
            }
        }
    }
    Ok(form)
}
