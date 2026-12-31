//! CloudFormation inline deployments and local console source edits.
//! The caller checks the identity, reads the current function, then saves
//! the edited function with its original revision as a write precondition.
use super::{Error, Result, store::Function};
#[cfg(any(test, not(target_family = "wasm"), feature = "browser-stack"))]
use serde_json::Value;
#[cfg(any(test, not(target_family = "wasm"), feature = "browser-stack"))]
use std::collections::BTreeMap;
use tenka_sim_core::{Host, id};
#[cfg(any(test, not(target_family = "wasm"), feature = "browser-stack"))]
use tenka_sim_python::package::MAX_CODE_BYTES;
use tenka_sim_python::package::{MAX_EXPANDED_BYTES, validate_code};
#[cfg(any(test, not(target_family = "wasm"), feature = "browser-stack"))]
use tenka_sim_rules::roles::{PREFIX, role_name};
use time::{OffsetDateTime, macros::format_description};

mod archive;
mod deflate;
#[cfg(test)]
mod tests;
mod wire;

const ENCODING: &str = "Handler source must be bounded UTF-8 with a UTF-8 Python encoding declaration; use ZIP upload for other encodings.";
pub(super) const MAX_BODY: usize = 6 * MAX_EXPANDED_BYTES + 1024;
fn invalid(s: impl Into<String>) -> Error {
    Error("InvalidParameterValueException", s.into())
}
#[cfg(any(test, not(target_family = "wasm"), feature = "browser-stack"))]
fn validation(s: impl Into<String>) -> Error {
    Error("ValidationError", s.into())
}

fn cookie(line: &str) -> Option<String> {
    let comment = line
        .trim_start_matches([' ', '\t', '\x0c'])
        .strip_prefix('#')?;
    for (i, _) in comment.match_indices("coding") {
        let Some(tail) = comment[i + 6..].strip_prefix([':', '=']) else {
            continue;
        };
        let codec = tail
            .trim_start_matches([' ', '\t'])
            .split(|c: char| !c.is_ascii_alphanumeric() && !"-_.".contains(c))
            .next()?;
        if !codec.is_empty() {
            return Some(codec.to_ascii_lowercase().replace('_', "-"));
        }
    }
    None
}

fn editable(source: &str) -> bool {
    if source.len() > MAX_EXPANDED_BYTES {
        return false;
    }
    let stripped = source.strip_prefix('\u{feff}');
    let mut lines = stripped.unwrap_or(source).split_inclusive(['\r', '\n']);
    let first = lines.next().unwrap_or_default();
    let first_text = first.trim_end_matches(['\r', '\n']);
    let codec = cookie(first_text).or_else(|| {
        let line = first_text.trim_start_matches([' ', '\t', '\x0c']);
        if !line.is_empty() && !line.starts_with('#') {
            return None;
        }
        let mut second = lines.next()?;
        if first.ends_with('\r') && second == "\n" {
            second = lines.next()?;
        }
        cookie(second)
    });
    codec.is_none_or(|c| {
        c == "utf-8"
            || c.starts_with("utf-8-")
            || stripped.is_none() && matches!(c.as_str(), "utf8" | "u8" | "utf" | "cp65001")
    })
}

pub(super) fn saved(f: &Function) -> Result<(String, String)> {
    let fail = |e: &str| invalid(format!("The saved package cannot be edited: {e}"));
    let validated = validate_code(&f.code, &f.handler).map_err(|e| fail(&e.to_string()))?;
    let (module, _) = f.handler.rsplit_once('.').ok_or_else(Error::internal)?;
    let path = format!("{}.py", module.replace('.', "/"));
    let bytes = validated
        .entries
        .into_iter()
        .find(|e| e.name == path)
        .and_then(|e| e.content)
        .ok_or_else(|| fail("Handler source is missing."))?;
    let source = String::from_utf8(bytes).map_err(|_| fail(ENCODING))?;
    if !editable(&source) {
        return Err(fail(ENCODING));
    }
    Ok((path, source))
}

fn stamp(host: &dyn Host, f: &mut Function) -> Result<()> {
    let revision = id::random_hex::<16>(host).map_err(|_| Error::internal())?;
    let modified = OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos())
        .map_err(|_| Error::internal())?
        .format(format_description!(
            "[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:3]+0000"
        ))
        .map_err(|_| Error::internal())?;
    f.modified = modified;
    f.revision = revision;
    Ok(())
}

pub(super) fn edit(host: &dyn Host, f: &mut Function, body: &[u8]) -> Result<String> {
    let (path, _) = saved(f)?;
    let (source, revision) = wire::input(body).map_err(|e| {
        if body.len() > MAX_BODY {
            Error::oversized(e)
        } else {
            invalid(e)
        }
    })?;
    if revision != f.revision {
        return Err(Error(
            "PreconditionFailedException",
            "Function revision changed.".into(),
        ));
    }
    if !editable(&source) {
        return Err(invalid(ENCODING));
    }
    let code = archive::replace(&f.code, &path, &source).map_err(invalid)?;
    validate_code(&code, &f.handler).map_err(|e| invalid(e.to_string()))?;
    stamp(host, f)?;
    f.code = code;
    Ok(source)
}

#[cfg(any(test, not(target_family = "wasm"), feature = "browser-stack"))]
fn environment(raw: Option<&Value>) -> Result<BTreeMap<String, String>> {
    let mut out = BTreeMap::new();
    let Some(raw) = raw else { return Ok(out) };
    let object = raw
        .as_object()
        .filter(|m| m.len() == 1)
        .ok_or_else(|| validation("Environment requires only Variables."))?;
    let variables = object
        .get("Variables")
        .and_then(Value::as_object)
        .ok_or_else(|| validation("Environment Variables must be an object."))?;
    let mut size = 0;
    for (key, value) in variables {
        let Some(value) = value.as_str().filter(|s| !s.contains('\0')) else {
            return Err(validation("Invalid function environment key/value."));
        };
        if key.len() < 2
            || !key.as_bytes()[0].is_ascii_alphabetic()
            || !key.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
        {
            return Err(validation("Invalid function environment key/value."));
        }
        size += key.len() + value.len();
        out.insert(key.clone(), value.into());
    }
    if out.len() > 64 || size > 4096 {
        return Err(validation("Environment exceeds local limits."));
    }
    Ok(out)
}

#[cfg(any(test, not(target_family = "wasm"), feature = "browser-stack"))]
fn tags(raw: Option<&Value>) -> Result<BTreeMap<String, String>> {
    let mut out = BTreeMap::new();
    let Some(raw) = raw else { return Ok(out) };
    let tags = raw
        .as_array()
        .filter(|a| a.len() <= 50)
        .ok_or_else(|| validation("Tags must be an array of at most 50 entries."))?;
    for item in tags {
        if !item.as_object().is_some_and(|m| m.len() == 2) {
            return Err(validation("Tags require Key and Value."));
        }
        let fail = || validation("Invalid or duplicate function tag.");
        let k = item["Key"]
            .as_str()
            .filter(|k| (1..=128).contains(&k.len()))
            .ok_or_else(fail)?;
        let v = item["Value"]
            .as_str()
            .filter(|v| v.len() <= 256)
            .ok_or_else(fail)?;
        if out.insert(k.into(), v.into()).is_some() {
            return Err(fail());
        }
    }
    Ok(out)
}

#[cfg(any(test, not(target_family = "wasm"), feature = "browser-stack"))]
pub(crate) fn compile(
    host: &dyn Host,
    region: &str,
    stack: &str,
    stack_id: &str,
    logical: &str,
    p: &Value,
) -> Result<Function> {
    for k in p.as_object().into_iter().flat_map(|m| m.keys()) {
        if !matches!(
            k.as_str(),
            "FunctionName"
                | "Description"
                | "Runtime"
                | "Handler"
                | "Timeout"
                | "MemorySize"
                | "Role"
                | "Environment"
                | "Tags"
                | "Code"
                | "PackageType"
                | "LoggingConfig"
        ) {
            return Err(validation(format!("Unsupported Lambda property: {k}")));
        }
    }
    let name = if let Some(raw) = p.get("FunctionName") {
        raw.as_str()
            .filter(|v| role_name(v))
            .ok_or_else(|| validation("Invalid Lambda FunctionName."))?
            .into()
    } else {
        let base = format!("{stack}-{logical}");
        let digest = crate::sdk::digest_text(format!("{stack_id}\0{logical}").as_bytes());
        format!("{}-{}", base.get(..47).unwrap_or(&base), &digest[..16])
    };
    if !role_name(&name) {
        return Err(validation("Cannot generate a valid Lambda function name."));
    }
    let handler = p["Handler"].as_str().unwrap_or_default();
    let role = p["Role"].as_str().unwrap_or_default();
    if p["Runtime"] != "python3.12"
        || !handler.starts_with("index.")
        || !role.strip_prefix(PREFIX).is_some_and(role_name)
    {
        return Err(validation(
            "Use Python 3.12, index.function and an existing local execution-role ARN.",
        ));
    }
    if p.get("PackageType").is_some_and(|v| v != "Zip") {
        return Err(validation("Only Zip package type is supported."));
    }
    let mut f = Function {
        name,
        region: region.into(),
        handler: handler.into(),
        role: role.into(),
        timeout: 3,
        ..Default::default()
    };
    if let Some(raw) = p.get("Description") {
        f.description = raw
            .as_str()
            .filter(|v| v.len() <= 256)
            .ok_or_else(|| validation("Description must be a string of at most 256 bytes."))?
            .into();
    }
    if let Some(raw) = p.get("Timeout") {
        f.timeout = raw
            .as_str()
            .and_then(|v| v.parse().ok())
            .filter(|n| (1..=60).contains(n))
            .ok_or_else(|| validation("Timeout must be 1–60 seconds."))?;
    }
    if let Some(raw) = p.get("LoggingConfig") {
        f.log_group = crate::logs::lambda::config(raw).map_err(|e| validation(format!("{e}.")))?;
    }
    if p.get("MemorySize").is_some_and(|v| v != "128") {
        return Err(validation("Only 128 MiB Lambda memory is supported."));
    }
    let fields = p["Code"]
        .as_object()
        .filter(|m| m.len() == 1)
        .ok_or_else(|| validation("Code requires only inline ZipFile Python source."))?;
    let source = fields
        .get("ZipFile")
        .and_then(Value::as_str)
        .filter(|s| (1..=MAX_CODE_BYTES).contains(&s.len()))
        .ok_or_else(|| validation("Inline Python source must be 1–256 KiB."))?;
    f.code = archive::inline(source).map_err(|_| {
        validation("Use a Python module.function handler and a ZIP of at most 256 KiB")
    })?;
    validate_code(&f.code, &f.handler).map_err(|e| validation(e.to_string()))?;
    f.environment = Some(environment(p.get("Environment"))?);
    f.tags = Some(tags(p.get("Tags"))?);
    stamp(host, &mut f)?;
    Ok(f)
}
