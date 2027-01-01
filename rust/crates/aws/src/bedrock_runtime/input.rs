//! Strict request decoding. Keep member order independent and reject duplicate
//! names before conversion to a map could discard them.
use super::{Error, Operation, Prompt, Turn, too_deep};
use crate::shared::wire::normalize;
use serde::Deserializer;
use serde::de::{MapAccess, Visitor};
use serde_json::value::RawValue;
use std::borrow::Cow;
use std::collections::BTreeMap;
use std::fmt;
use tenka_sim_rules::policy::quoted_key;

type Fields<'a> = BTreeMap<String, &'a RawValue>;
type Result<T> = std::result::Result<T, Error>;
use Error::Invalid;

// The names so far, and the first one that is repeated. Go stops there and
// never looks at the rest of the object.
#[derive(Default)]
struct Members<'a> {
    fields: Fields<'a>,
    repeated: Option<String>,
}

impl<'de> Visitor<'de> for &mut Members<'de> {
    type Value = ();

    fn expecting(&self, writer: &mut fmt::Formatter<'_>) -> fmt::Result {
        writer.write_str("an object")
    }

    fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> std::result::Result<(), A::Error> {
        while let Some((name, value)) = map.next_entry::<String, &RawValue>()? {
            if self.fields.insert(name.clone(), value).is_some() {
                self.repeated = Some(name);
                return Err(serde::de::Error::custom("repeated"));
            }
        }
        Ok(())
    }
}

pub(crate) fn members<'a>(raw: &'a str, at: &str) -> Result<Fields<'a>> {
    let mut decoder = serde_json::Deserializer::from_str(raw);
    let mut found = Members::default();
    let result = decoder
        .deserialize_map(&mut found)
        .and_then(|()| decoder.end());
    if let Some(name) = found.repeated {
        return Err(Invalid(format!(
            "{at} member {} is repeated.",
            quoted_key(&name)
        )));
    }
    result.map_err(|_| Invalid(format!("{at} must be one JSON object.")))?;
    Ok(found.fields)
}

fn object<'a>(raw: &'a str, at: &str, allowed: &[&str]) -> Result<Fields<'a>> {
    let fields = members(raw, at)?;
    for (name, value) in &fields {
        if !allowed.contains(&name.as_str()) {
            return Err(Invalid(format!(
                "{at} member {} is not supported by the simulator's local text-only adapter.",
                quoted_key(name)
            )));
        }
        if value.get() == "null" {
            return Err(Invalid(format!(
                "{at} member {} cannot be null.",
                quoted_key(name)
            )));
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
                        "{path} member {} is not supported; only text content is available.",
                        quoted_key(name)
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
                    "{path} content type {} is not supported; only text content is available.",
                    quoted_key(&kind)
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

fn turns(fields: &Fields<'_>, converse: bool) -> Result<Vec<Turn>> {
    let mut turns = Vec::<Turn>::new();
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
        turns.push(Turn {
            assistant: role == "assistant",
            text: content(body, &format!("{at}.content"), converse)?,
        });
    }
    if turns[0].assistant {
        return Err(Invalid("The first message must use the user role.".into()));
    }
    if turns[turns.len() - 1].assistant {
        return Err(Invalid("The last message must use the user role; assistant prefill is not supported by the local adapter.".into()));
    }
    if converse
        && turns
            .windows(2)
            .any(|pair| pair[0].assistant == pair[1].assistant)
    {
        return Err(Invalid(
            "A conversation must alternate between user and assistant roles.".into(),
        ));
    }
    Ok(turns)
}

/// The body as Go reads it: valid UTF-8, with each unpaired surrogate escape
/// replaced.
pub(super) fn normal(body: &[u8]) -> Result<Cow<'_, str>> {
    let invalid = |_| Invalid("The request body must be valid UTF-8 JSON.".into());
    std::str::from_utf8(body).map_err(invalid)?;
    Ok(match normalize(body) {
        Cow::Borrowed(bytes) => Cow::Borrowed(std::str::from_utf8(bytes).map_err(invalid)?),
        Cow::Owned(bytes) => Cow::Owned(String::from_utf8_lossy(&bytes).into_owned()),
    })
}

pub(super) fn decode<'a>(operation: Operation<'_>, raw: &'a str) -> Result<(String, Fields<'a>)> {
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
    if too_deep(raw) {
        return Err(Invalid(format!("{at} must be one JSON object.")));
    }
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

/// The conversation and the settings of a body that decode accepted.
pub(super) fn prompt(fields: &Fields<'_>, converse: bool) -> Result<Prompt> {
    let mut prompt = Prompt {
        system: String::new(),
        turns: Vec::new(),
        max_tokens: 1024,
        temperature: None,
        top_p: None,
        top_k: None,
    };
    if !converse {
        prompt.max_tokens = integer(fields["max_tokens"], "max_tokens", 8192)?;
    }
    prompt.turns = turns(fields, converse)?;
    if let Some(system) = fields.get("system") {
        prompt.system = content(system, "system", converse)?;
    }
    let nested = match fields.get("inferenceConfig") {
        Some(config) => object(
            config.get(),
            "inferenceConfig",
            &["maxTokens", "temperature", "topP"],
        )?,
        None => Fields::new(),
    };
    if let Some(n) = nested.get("maxTokens") {
        prompt.max_tokens = integer(n, "inferenceConfig.maxTokens", 8192)?;
    }
    let (settings, prefix, top_p) = if converse {
        (&nested, "inferenceConfig.", "topP")
    } else {
        (fields, "", "top_p")
    };
    let unit = |name: &str| {
        let Some(raw) = settings.get(name) else {
            return Ok(None);
        };
        serde_json::from_str::<f64>(raw.get())
            .ok()
            .filter(|n| (0.0..=1.0).contains(n))
            .map(Some)
            .ok_or_else(|| Invalid(format!("{prefix}{name} must be a number from 0 to 1.")))
    };
    prompt.temperature = unit("temperature")?;
    prompt.top_p = unit(top_p)?;
    prompt.top_k = settings
        .get("top_k")
        .map(|n| integer(n, "top_k", 500))
        .transpose()?;
    Ok(prompt)
}
