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
fn code_value(value: &Value) -> Result<Vec<u8>> {
    if let Some(values) = value.as_array() {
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
    .decode(
        if value.is_null() {
            ""
        } else {
            value.as_str().ok_or_else(bad)?
        }
        .replace(['\r', '\n'], ""),
    )
    .map_err(|_| bad())
}
// Keep each occurrence until it has been decoded. Go merges repeated structs
// and maps, but still rejects a wrong type hidden by a later valid field.
fn merge(target: &mut Value, key: &str, raw: &str) -> Result<()> {
    use crate::parameters::wire::Fields;
    if raw == "null" {
        if matches!(
            key,
            "Tags"
                | "Variables"
                | "Environment"
                | "LoggingConfig"
                | "ZipFile"
                | "MemorySize"
                | "Timeout"
        ) {
            *target = Value::Null;
        }
        return Ok(());
    }
    match key {
        "Code" | "Environment" | "Tags" | "Variables" | "LoggingConfig" => {
            let Fields(entries) = serde_json::from_str(raw).map_err(|_| bad())?;
            if target.is_null() {
                *target = json!({});
            }
            for (name, data) in entries {
                let raw = data.get();
                match key {
                    "Code" if name.eq_ignore_ascii_case("ZipFile") => {
                        merge(&mut target["ZipFile"], "ZipFile", raw)?
                    }
                    "Environment" if name.eq_ignore_ascii_case("Variables") => {
                        merge(&mut target["Variables"], "Variables", raw)?
                    }
                    "Code" | "Environment" => return Err(bad()),
                    "LoggingConfig" => {
                        target[name] = serde_json::from_str(raw).map_err(|_| bad())?
                    }
                    _ => {
                        target[name] = json!(
                            serde_json::from_str::<Option<String>>(raw)
                                .map_err(|_| bad())?
                                .unwrap_or_default()
                        )
                    }
                }
            }
        }
        "ZipFile" => {
            let mut bytes: Value = serde_json::from_str(raw).map_err(|_| bad())?;
            // encoding/json leaves a byte unmodified for null. A repeated
            // array can reuse bytes supplied by the preceding field.
            if let Some(items) = bytes.as_array_mut()
                && items.iter().any(Value::is_null)
            {
                let prior = code_value(target)?;
                for (i, entry) in items.iter_mut().enumerate() {
                    if entry.is_null() {
                        *entry = json!(prior.get(i).copied().unwrap_or_default());
                    }
                }
            }
            code_value(&bytes)?;
            *target = bytes;
        }
        "Timeout" | "MemorySize" => *target = json!(raw.parse::<i64>().map_err(|_| bad())?),
        _ => *target = json!(serde_json::from_str::<String>(raw).map_err(|_| bad())?),
    }
    Ok(())
}
fn decode(body: &[u8]) -> Result<(Value, BTreeMap<String, bool>)> {
    use crate::parameters::wire::{Fields, normalize};
    let bytes = normalize(body);
    let Some(Fields(entries)) =
        serde_json::from_slice::<Option<Fields>>(&bytes).map_err(|_| bad())?
    else {
        return Err(Error::invalid("Expected a function request object."));
    };
    let mut fields = BTreeMap::new();
    let mut obj = json!({});
    for (key, data) in entries {
        let name = CREATE
            .iter()
            .chain(UPDATE)
            .find(|k| k.eq_ignore_ascii_case(&key))
            .ok_or_else(bad)?;
        merge(&mut obj[*name], name, data.get())?;
        fields.insert(key, data.get() == "null");
    }
    Ok((obj, fields))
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
        return Err(Error::oversized("Function request exceeds 384 KiB."));
    }
    let (obj, fields) = decode(body)?;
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
    let bytes = code_value(&obj["Code"]["ZipFile"])?;
    let update = code_value(&obj["ZipFile"])?;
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

#[test]
fn validate_each_input_before_merging_maps() {
    for input in [
        r#"{"Timeout":1e1}"#,
        r#"{"RevisionId":7,"RevisionId":"r"}"#,
        r#"{"ZipFile":42,"ZipFile":""}"#,
        r#"{"Tags":{"a":1,"a":"ok"}}"#,
    ] {
        assert_eq!(decode(input.as_bytes()).unwrap_err().1, bad().1);
    }
    let (obj,_)=decode(br#"{"Tags":{"k":"v"},"Tags":{"x":"y"},"Environment":{"variables":{"a":"A"}},"Environment":{"Variables":{"b":"B"}},"Code":{"zipFile":"YQ=="},"Code":{}}"#).unwrap();
    assert_eq!(obj["Tags"], json!({"k":"v","x":"y"}));
    assert_eq!(obj["Environment"]["Variables"], json!({"a":"A","b":"B"}));
    assert_eq!(obj["Code"]["ZipFile"], "YQ==");
}

#[test]
fn null_byte_uses_the_existing_or_zero_value() {
    let (obj, _) = decode(br#"{"ZipFile":"YWI=","ZipFile":[null,255,null]}"#).unwrap();
    assert_eq!(code_value(&obj["ZipFile"]).unwrap(), [97, 255, 0]);
}
