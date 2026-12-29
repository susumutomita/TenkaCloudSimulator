use super::*;
use base64::{
    Engine, alphabet,
    engine::{GeneralPurpose, GeneralPurposeConfig},
};
use tenka_sim_python::package::validate_code;
use time::{OffsetDateTime, macros::format_description};

const CREATE: &[&str] = &[
    "FunctionName",
    "Runtime",
    "Role",
    "Handler",
    "Description",
    "Timeout",
    "MemorySize",
    "PackageType",
    "Code",
    "Environment",
    "Tags",
    "LoggingConfig",
];
const UPDATE: &[&str] = &["ZipFile", "RevisionId"];
fn bad() -> Error {
    Error::invalid("Use one supported JSON function request.")
}
fn text<'a>(obj: &'a Value, key: &str) -> Result<&'a str> {
    if obj[key].is_null() {
        Ok("")
    } else {
        obj[key].as_str().ok_or_else(bad)
    }
}
fn number(obj: &Value, key: &str, default: i64) -> Result<i64> {
    if obj[key].is_null() {
        Ok(default)
    } else {
        obj[key].as_i64().ok_or_else(bad)
    }
}
fn strings(value: &Value) -> Result<Option<BTreeMap<String, String>>> {
    if value.is_null() {
        return Ok(None);
    }
    value
        .as_object()
        .ok_or_else(bad)?
        .keys()
        .map(|k| Ok((k.clone(), text(value, k)?.to_owned())))
        .collect::<Result<_>>()
        .map(Some)
}
fn code(obj: &Value) -> Result<Vec<u8>> {
    if let Some(values) = obj["ZipFile"].as_array() {
        return values
            .iter()
            .map(|v| {
                v.as_u64()
                    .and_then(|n| u8::try_from(n).ok())
                    .ok_or_else(bad)
            })
            .collect();
    }
    GeneralPurpose::new(
        &alphabet::STANDARD,
        GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
    )
    .decode(text(obj, "ZipFile")?.replace(['\r', '\n'], ""))
    .map_err(|_| bad())
}
// Go decodes struct names case-insensitively before enforcing the original
// top-level field names. Nested names only undergo the first check.
fn canonical(obj: &mut Value, allowed: &[&str]) -> Result<()> {
    if obj.is_null() {
        return Ok(());
    }
    let fields = obj.as_object_mut().ok_or_else(bad)?;
    for (key, v) in std::mem::take(fields) {
        let name = allowed
            .iter()
            .find(|n| n.eq_ignore_ascii_case(&key))
            .ok_or_else(bad)?;
        fields.insert((*name).into(), v);
    }
    Ok(())
}
pub(super) fn save(
    db: &mut Connection,
    host: &dyn Host,
    region: &str,
    name: &str,
    body: &[u8],
    auth: &mut dyn FnMut(&str, &str) -> Result<()>,
) -> Result<(u16, Option<Value>)> {
    if body.len() > rules::MAX_BODY {
        return Err(Error::invalid("Function request exceeds 384 KiB."));
    }
    let obj: Value =
        serde_json::from_slice(&tenka_sim_core::policy::normalize_json(body)).map_err(|_| bad())?;
    if obj.is_null() {
        return Err(Error::invalid("Expected a function request object."));
    }
    let fields = obj.as_object().ok_or_else(bad)?;
    let fields: Vec<_> = fields
        .iter()
        .map(|(k, v)| (k.clone(), v.is_null()))
        .collect();
    let mut obj = obj;
    canonical(&mut obj, &[CREATE, UPDATE].concat())?;
    if let Some(code) = obj.get_mut("Code") {
        canonical(code, &["ZipFile"])?;
    }
    if let Some(env) = obj.get_mut("Environment") {
        canonical(env, &["Variables"])?;
    }
    if !obj["LoggingConfig"].is_null() && !obj["LoggingConfig"].is_object() {
        return Err(bad());
    }
    let function = text(&obj, "FunctionName")?;
    let runtime = text(&obj, "Runtime")?;
    let role = text(&obj, "Role")?;
    let handler = text(&obj, "Handler")?;
    let description = text(&obj, "Description")?;
    let revision = text(&obj, "RevisionId")?;
    let package = text(&obj, "PackageType")?;
    let timeout = number(&obj, "Timeout", 3)?;
    let memory = number(&obj, "MemorySize", 128)?;
    let tags = strings(&obj["Tags"])?;
    let environment = if obj["Environment"].is_null() {
        Some(BTreeMap::new())
    } else {
        strings(&obj["Environment"]["Variables"])?
    };
    let bytes = code(&obj["Code"])?;
    let update = code(&obj)?;
    let creating = name.is_empty();
    let allowed = if creating { CREATE } else { UPDATE };
    for (key, is_null) in fields {
        if !allowed.contains(&key.as_str()) || is_null {
            return Err(Error::invalid(format!(
                "Unsupported or null function field: {key}"
            )));
        }
    }
    let mut f = if creating {
        if !rules::name(function)
            || runtime != "python3.12"
            || !rules::role(role)
            || !matches!(package, "" | "Zip")
            || memory != 128
            || description.len() > 256
        {
            return Err(Error::invalid(
                "Use a named Python 3.12 ZIP function, a local execution-role ARN and 128 MiB memory.",
            ));
        }
        let target = arn(region, function);
        auth("lambda:CreateFunction", &target)?;
        auth("iam:PassRole", role)?;
        if tags.as_ref().is_some_and(|t| !t.is_empty()) {
            auth("lambda:TagResource", &target)?;
        }
        if !(1..=60).contains(&timeout) {
            return Err(Error::invalid("Timeout must be 1–60 seconds."));
        }
        let log_group = if let Some(config) = obj.get("LoggingConfig") {
            crate::logs::lambda::config(config).map_err(|e| Error::invalid(format!("{e}.")))?
        } else {
            String::new()
        };
        Function {
            name: function.into(),
            region: region.into(),
            role: role.into(),
            handler: handler.into(),
            description: description.into(),
            timeout,
            code: bytes,
            environment,
            tags,
            log_group,
            ..Default::default()
        }
    } else {
        auth("lambda:UpdateFunctionCode", &arn(region, name))?;
        let mut f = store::get(db, region, name)?;
        f.code = update;
        f
    };
    validate_code(&f.code, &f.handler).map_err(|e| Error::invalid(e.to_string()))?;
    let mut size = 0;
    for (key, value) in f.environment.iter().flatten() {
        if !rules::env(key, value) {
            return Err(Error::invalid("Invalid environment key/value."));
        }
        size += key.len() + value.len();
    }
    if size > 4096
        || f.environment.as_ref().is_some_and(|e| e.len() > 64)
        || f.tags.as_ref().is_some_and(|t| t.len() > 50)
    {
        return Err(Error::invalid("Environment or tags exceed local limits."));
    }
    if f.tags
        .iter()
        .flatten()
        .any(|(k, v)| k.is_empty() || k.len() > 128 || v.len() > 256)
    {
        return Err(Error::invalid("Invalid function tag."));
    }
    f.revision = tenka_sim_core::id::random_hex::<16>(host).map_err(|_| Error::internal())?;
    f.modified = OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos())
        .map_err(|_| Error::internal())?
        .format(format_description!(
            "[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:3]+0000"
        ))
        .map_err(|_| Error::internal())?;
    let tx = db.transaction()?;
    store::save(&tx, host, &mut f, creating, revision)?;
    tx.commit()?;
    Ok((if creating { 201 } else { 200 }, Some(configuration(&f))))
}
