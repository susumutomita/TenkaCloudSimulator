//! Decode nested fields with the pinned schema before applying service checks.
use super::*;
fn duration(s: &str) -> bool {
    let Some(s) = s.strip_suffix('s') else {
        return false;
    };
    let s = s.strip_prefix('-').unwrap_or(s);
    let digits = |v: &str| !v.is_empty() && v.bytes().all(|b| b.is_ascii_digit());
    match s.split_once('.') {
        Some((a, b)) => digits(a) && digits(b) && b.len() <= 9,
        None => digits(s),
    }
}

fn decode(v: &mut Value, p: &Value, depth: usize, left: &mut usize) -> Result<()> {
    if depth > 24 || *left == 0 {
        return Err(invalid(
            "Metadata exceeds the simulator nesting or size limit.",
        ));
    }
    *left -= 1;
    let p = match p["$ref"].as_str() {
        Some(r) => &MODEL["schemas"][r],
        None => p,
    };
    let bad = || invalid("Invalid field type or value.");
    match p["type"].as_str() {
        Some("object") => {
            let obj = v.as_object_mut().ok_or_else(bad)?;
            let fields = p.get("properties");
            for (k, value) in obj.iter_mut() {
                let field = match fields {
                    Some(map) => map.get(k).ok_or_else(|| invalid("Unknown field."))?,
                    None => p.get("additionalProperties").ok_or_else(unsupported)?,
                };
                decode(value, field, depth + 1, left)?;
            }
            if let Some(map) = fields {
                obj.retain(|k, _| map[k]["readOnly"] != true);
            }
        }
        Some("array") => {
            for item in v.as_array_mut().ok_or_else(bad)? {
                decode(item, &p["items"], depth + 1, left)?;
            }
        }
        Some("boolean") if v.is_boolean() => {}
        Some("integer" | "string") if p["format"] == "int32" || p["format"] == "int64" => {
            let n = v
                .as_i64()
                .or_else(|| v.as_str()?.parse::<i64>().ok())
                .ok_or_else(bad)?;
            *v = if p["format"] == "int32" {
                i32::try_from(n).map_err(|_| bad())?.into()
            } else {
                n.to_string().into()
            };
        }
        Some("string") => {
            let s = v.as_str().ok_or_else(bad)?;
            if s.len() > catalog::DOCUMENT_LIMIT
                || p["enum"].as_array().is_some_and(|a| !a.contains(v))
            {
                return Err(bad());
            }
            match p["format"].as_str() {
                None => {}
                Some("google-duration") if duration(s) => {}
                Some("google-datetime") => {
                    *v = OffsetDateTime::parse(s, &Rfc3339)
                        .map_err(|_| bad())?
                        .to_offset(time::UtcOffset::UTC)
                        .format(&Rfc3339)
                        .map_err(|_| bad())?
                        .into();
                }
                _ => return Err(bad()),
            }
        }
        _ => return Err(bad()),
    }
    Ok(())
}

fn required(v: &Value, name: &str) -> Result<()> {
    if v.is_null() || v == "" {
        return Err(invalid(&format!("Field '{name}' is required.")));
    }
    Ok(())
}

pub(super) fn validate(body: &mut Value, schema: &str, op: &spec::Operation<'_>) -> Result<()> {
    let model = &MODEL["schemas"][schema];
    let mut left = 4096;
    decode(body, model, 0, &mut left)?;
    let create = op.action == Action::Create;
    match op.collection["ID"].as_str() {
        Some("zones") => {
            if create {
                required(
                    &body["resourceSpec"]["locationType"],
                    "resourceSpec.locationType",
                )?;
            }
            if let Some(spec) = body.get("discoverySpec") {
                required(&spec["enabled"], "discoverySpec.enabled")?;
            }
        }
        Some("assets") if create => required(&body["resourceSpec"]["type"], "resourceSpec.type")?,
        Some("entryTypes") => {
            if let Some(items) = body["requiredAspects"].as_array() {
                for item in items {
                    required(&item["type"], "requiredAspects.type")?;
                }
            }
        }
        Some("aspectTypes") if create || body.get("metadataTemplate").is_some() => {
            for key in ["name", "type"] {
                required(
                    &body["metadataTemplate"][key],
                    &format!("metadataTemplate.{key}"),
                )?;
            }
        }
        Some("terms" | "categories") if create => {
            let path: Vec<_> = body["parent"]
                .as_str()
                .unwrap_or_default()
                .split('/')
                .collect();
            if path.contains(&"")
                || !matches!(
                    path.as_slice(),
                    ["projects", _, "locations", _, "glossaries", _]
                        | [
                            "projects",
                            _,
                            "locations",
                            _,
                            "glossaries",
                            _,
                            "categories",
                            _
                        ]
                )
            {
                return Err(invalid(
                    "Field 'parent' must name a glossary or glossary category.",
                ));
            }
        }
        _ => {}
    }
    if create {
        for (k, p) in model["properties"].as_object().ok_or_else(internal)? {
            if p["required"] == true
                && p["readOnly"] != true
                && k != "name"
                && body.get(k).is_none()
            {
                return Err(invalid(&format!("Field '{k}' is required.")));
            }
        }
    }
    Ok(())
}
