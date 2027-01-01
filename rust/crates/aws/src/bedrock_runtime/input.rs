//! Strict request decoding. Keep member order independent and reject duplicate
//! names before conversion to a map could discard them.
use super::{Error, Operation};
use serde::Deserializer;
use serde::de::{MapAccess, Visitor};
use serde_json::value::RawValue;
use serde_json::{Value, json};
use std::collections::BTreeMap;
use std::fmt;

type Fields<'a> = BTreeMap<String, &'a RawValue>;
type Result<T> = std::result::Result<T, Error>;
use Error::Invalid;

struct Members;

impl<'de> Visitor<'de> for Members {
    type Value = std::result::Result<Fields<'de>, String>;

    fn expecting(&self, writer: &mut fmt::Formatter<'_>) -> fmt::Result {
        writer.write_str("an object")
    }

    fn visit_map<A: MapAccess<'de>>(
        self,
        mut map: A,
    ) -> std::result::Result<Self::Value, A::Error> {
        let mut fields = Fields::new();
        let mut duplicate = None;
        while let Some((name, value)) = map.next_entry::<String, &RawValue>()? {
            if fields.insert(name.clone(), value).is_some() && duplicate.is_none() {
                duplicate = Some(name);
            }
        }
        Ok(match duplicate {
            Some(name) => Err(name),
            None => Ok(fields),
        })
    }
}

fn members<'a>(raw: &'a str, at: &str) -> Result<Fields<'a>> {
    let malformed = || Invalid(format!("{at} must be one JSON object."));
    let mut decoder = serde_json::Deserializer::from_str(raw);
    let fields = decoder
        .deserialize_map(Members)
        .map_err(|_| malformed())?
        .map_err(|name| Invalid(format!("{at} member {name:?} is repeated.")))?;
    decoder.end().map_err(|_| malformed())?;
    Ok(fields)
}

fn object<'a>(raw: &'a str, at: &str, allowed: &[&str]) -> Result<Fields<'a>> {
    let fields = members(raw, at)?;
    for (name, value) in &fields {
        if !allowed.contains(&name.as_str()) {
            return Err(Invalid(format!(
                "{at} member {name:?} is not supported by the simulator's local text-only adapter."
            )));
        }
        if value.get() == "null" {
            return Err(Invalid(format!("{at} member {name:?} cannot be null.")));
        }
    }
    Ok(fields)
}

fn string(raw: &RawValue, at: &str) -> Result<String> {
    serde_json::from_str(raw.get()).map_err(|_| Invalid(format!("{at} must be a string.")))
}

fn text(raw: &RawValue, at: &str) -> Result<String> {
    let s = string(raw, at)?;
    if s.trim().is_empty() {
        return Err(Invalid(format!("{at} must contain non-whitespace text.")));
    }
    Ok(s)
}

fn array<'a>(raw: &'a RawValue, at: &str, min: usize, max: usize) -> Result<Vec<&'a RawValue>> {
    let values: Vec<&RawValue> =
        serde_json::from_str(raw.get()).map_err(|_| Invalid(format!("{at} must be an array.")))?;
    if !(min..=max).contains(&values.len()) {
        return Err(Invalid(format!("{at} must contain {min}–{max} items.")));
    }
    Ok(values)
}

fn integer(raw: &RawValue, at: &str, max: u32) -> Result<u32> {
    raw.get()
        .parse()
        .ok()
        .filter(|n| (1..=max).contains(n))
        .ok_or_else(|| Invalid(format!("{at} must be an integer from 1 to {max}.")))
}

fn content(raw: &RawValue, at: &str, converse: bool) -> Result<String> {
    if !converse && raw.get().starts_with('"') {
        return text(raw, at);
    }
    let min = usize::from(!converse || at != "system");
    let mut parts = Vec::new();
    for (i, block) in array(raw, at, min, 64)?.into_iter().enumerate() {
        let path = format!("{at}[{i}]");
        if converse {
            let fields = members(block.get(), &path)?;
            if fields.len() != 1 {
                return Err(Invalid(format!("{path} must set exactly one member.")));
            }
            if let Some((name, value)) = fields.first_key_value() {
                if name != "text" {
                    return Err(Invalid(format!(
                        "{path} member {name:?} is not supported; only text content is available."
                    )));
                }
                if value.get() == "null" {
                    return Err(Invalid(format!(
                        "{path}.text must contain non-whitespace text."
                    )));
                }
                parts.push(text(value, &format!("{path}.text"))?);
            }
        } else {
            let fields = object(block.get(), &path, &["type", "text"])?;
            let kind = fields
                .get("type")
                .ok_or_else(|| Invalid(format!("{path}.type must be a string.")))?;
            let kind = string(kind, &format!("{path}.type"))?;
            if kind != "text" {
                return Err(Invalid(format!(
                    "{path} content type {kind:?} is not supported; only text content is available."
                )));
            }
            let body = fields
                .get("text")
                .ok_or_else(|| Invalid(format!("{path}.text is required.")))?;
            parts.push(text(body, &format!("{path}.text"))?);
        }
    }
    Ok(parts.join("\n"))
}

fn turns(fields: &Fields<'_>, converse: bool) -> Result<Vec<Value>> {
    let mut turns = Vec::new();
    for (i, raw) in array(fields["messages"], "messages", 1, 500)?
        .into_iter()
        .enumerate()
    {
        let at = format!("messages[{i}]");
        let item = object(raw.get(), &at, &["role", "content"])?;
        let (Some(role), Some(body)) = (item.get("role"), item.get("content")) else {
            return Err(Invalid(format!("{at} requires role and content.")));
        };
        let role = string(role, &format!("{at}.role"))?;
        if !matches!(role.as_str(), "user" | "assistant") {
            return Err(Invalid(format!("{at}.role must be user or assistant.")));
        }
        let body = content(body, &format!("{at}.content"), converse)?;
        turns.push(json!({"role":role,"content":body}));
    }
    if turns[0]["role"] != "user" {
        return Err(Invalid("The first message must use the user role.".into()));
    }
    if turns[turns.len() - 1]["role"] != "user" {
        return Err(Invalid("The last message must use the user role; assistant prefill is not supported by the local adapter.".into()));
    }
    if converse
        && turns
            .windows(2)
            .any(|pair| pair[0]["role"] == pair[1]["role"])
    {
        return Err(Invalid(
            "A conversation must alternate between user and assistant roles.".into(),
        ));
    }
    if let Some(system) = fields.get("system") {
        let system = content(system, "system", converse)?;
        if !system.is_empty() {
            turns.insert(0, json!({"role":"system","content":system}));
        }
    }
    Ok(turns)
}

pub(super) fn decode<'a>(operation: Operation<'_>, body: &'a [u8]) -> Result<(String, Fields<'a>)> {
    let raw = std::str::from_utf8(body)
        .map_err(|_| Invalid("The request body must be valid UTF-8 JSON.".into()))?;
    let mut allowed = vec!["system", "messages"];
    let mut required = vec!["messages"];
    let at = if matches!(operation, Operation::Converse(_)) {
        allowed.push("inferenceConfig");
        "The Converse request"
    } else {
        let id = if matches!(operation, Operation::InvokeModel(_)) {
            "anthropic_version"
        } else {
            "model"
        };
        required = vec![id, "max_tokens", "messages"];
        allowed.extend([id, "max_tokens"]);
        if !matches!(operation, Operation::Claude("2026-10-21")) {
            allowed.extend(["temperature", "top_p", "top_k"]);
        }
        if let Operation::Claude(version) = operation {
            if !matches!(version, "2026-10-21" | "2023-06-01") {
                return Err(Invalid(
                    "anthropic-version must be one of 2026-10-21, 2023-06-01.".into(),
                ));
            }
            allowed.push("stream");
        }
        "The Anthropic Messages body"
    };
    let fields = object(raw, at, &allowed)?;
    for name in required {
        if !fields.contains_key(name) {
            return Err(Invalid(format!("{name} is required.")));
        }
    }
    let id = match operation {
        Operation::InvokeModel(id) => {
            if string(fields["anthropic_version"], "anthropic_version")? != "bedrock-2023-05-31" {
                return Err(Invalid(
                    "anthropic_version must be bedrock-2023-05-31.".into(),
                ));
            }
            id.to_owned()
        }
        Operation::Converse(id) => id.to_owned(),
        Operation::Claude(_) => {
            let id = string(fields["model"], "model")?;
            if fields.get("stream").is_some_and(|v| v.get() != "false") {
                return Err(Invalid(
                    "stream must be false. The simulator does not stream answers.".into(),
                ));
            }
            id
        }
    };
    Ok((id, fields))
}

pub(super) fn chat(fields: Fields<'_>, local: &str, converse: bool) -> Result<Vec<u8>> {
    let mut limit = if converse {
        1024
    } else {
        integer(fields["max_tokens"], "max_tokens", 8192)?
    };
    let messages = turns(&fields, converse)?;
    let (config, prefix, top_p) = if converse {
        let config = fields
            .get("inferenceConfig")
            .map(|v| {
                object(
                    v.get(),
                    "inferenceConfig",
                    &["maxTokens", "temperature", "topP"],
                )
            })
            .transpose()?
            .unwrap_or_default();
        if let Some(n) = config.get("maxTokens") {
            limit = integer(n, "inferenceConfig.maxTokens", 8192)?;
        }
        (config, "inferenceConfig.", "topP")
    } else {
        (fields, "", "top_p")
    };
    let mut options = json!({"num_predict":limit});
    for (name, key) in [("temperature", "temperature"), (top_p, "top_p")] {
        if let Some(raw) = config.get(name) {
            let n = serde_json::from_str::<f64>(raw.get())
                .ok()
                .filter(|n| (0.0..=1.0).contains(n))
                .ok_or_else(|| Invalid(format!("{prefix}{name} must be a number from 0 to 1.")))?;
            options[key] = json!(n);
        }
    }
    if let Some(n) = config.get("top_k") {
        options["top_k"] = json!(integer(n, "top_k", 500)?);
    }
    encode(local, messages, options)
}

pub(super) fn encode(
    local: &str,
    messages: impl serde::Serialize,
    options: Value,
) -> Result<Vec<u8>> {
    let encoded = serde_json::to_string(
        &json!({"model":local,"messages":messages,"stream":false,"options":options}),
    )
    .map_err(|_| Error::Backend(0, super::Reason::Encoding))?;
    // Go's JSON encoder still escapes the line and paragraph separators
    // with HTML escaping disabled. Apply the transport cap to encoded bytes.
    let mut bytes = if encoded.contains(['\u{2028}', '\u{2029}']) {
        encoded
            .replace('\u{2028}', r"\u2028")
            .replace('\u{2029}', r"\u2029")
            .into_bytes()
    } else {
        encoded.into_bytes()
    };
    bytes.push(b'\n');
    if bytes.len() > 2 << 20 {
        return Err(Error::TranslatedTooLarge);
    }
    Ok(bytes)
}
