//! Definition validation for CreateStateMachine and UpdateStateMachine.
//! The caller supplies the normalized definition string, if present, and
//! maps a rejection to InvalidDefinition. No state is executed here.
use serde::{
    Deserialize, Deserializer,
    de::{MapAccess, Visitor},
};
use serde_json::value::RawValue;
use std::{collections::BTreeMap, fmt};

const INVALID: &str =
    "The definition must be an Amazon States Language object with StartAt and States.";

// Keep source order for Go struct fields. Decoding a second object into
// the same States map merges its entries, while null clears the map.
struct Members<'a>(Vec<(String, &'a RawValue)>);
impl<'de> Deserialize<'de> for Members<'de> {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct Object;
        impl<'de> Visitor<'de> for Object {
            type Value = Members<'de>;
            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("JSON object")
            }
            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
                let mut fields = Vec::new();
                while let Some(pair) = map.next_entry()? {
                    fields.push(pair);
                }
                Ok(Members(fields))
            }
        }
        d.deserialize_map(Object)
    }
}

fn state_type(value: &RawValue) -> Option<String> {
    let mut kind = None;
    for (key, v) in serde_json::from_str::<Members<'_>>(value.get()).ok()?.0 {
        if key.eq_ignore_ascii_case("Type") && v.get() != "null" {
            kind = Some(serde_json::from_str(v.get()).ok()?);
        }
    }
    kind
}

fn definition(text: &str) -> Option<(String, BTreeMap<String, &RawValue>)> {
    // json.Unmarshal rejects any trailing data and limits nesting to 10,000,
    // even for uninterpreted fields. The raw visitor skips nested values.
    let fields = serde_json::from_str::<Members<'_>>(text).ok()?;
    let mut depth = 0usize;
    let mut quoted = false;
    let mut bytes = text.bytes();
    while let Some(b) = bytes.next() {
        match b {
            b'\\' if quoted => {
                bytes.next();
            }
            b'"' => quoted = !quoted,
            b'{' | b'[' if !quoted => {
                depth += 1;
                if depth > 10_000 {
                    return None;
                }
            }
            b'}' | b']' if !quoted => depth -= 1,
            _ => {}
        }
    }
    let mut start = String::new();
    let mut states = BTreeMap::new();
    for (name, value) in fields.0 {
        // The long s shares the simple fold of ASCII S.
        let name = name.replace('ſ', "s");
        if name.eq_ignore_ascii_case("StartAt") && value.get() != "null" {
            start = serde_json::from_str(value.get()).ok()?;
        } else if name.eq_ignore_ascii_case("States") {
            if value.get() == "null" {
                states.clear()
            } else {
                states.extend(serde_json::from_str::<Members<'_>>(value.get()).ok()?.0);
            }
        }
    }
    (!start.is_empty() && !states.is_empty()).then_some((start, states))
}

pub(super) fn state_machine_definition(text: Option<&str>) -> Result<(), String> {
    let Some(text) = text else {
        return Ok(());
    };
    let (start, states) = definition(text).ok_or(INVALID)?;
    validate(
        states.contains_key(&start),
        states
            .into_iter()
            .map(|(name, state)| (name, state_type(state))),
    )
}

fn validate(
    has_start: bool,
    states: impl Iterator<Item = (String, Option<String>)>,
) -> Result<(), String> {
    if !has_start {
        return Err("StartAt must name a state in States.".into());
    }
    for (name, state) in states {
        // Go uses a delimited substring check, including for compound type names.
        if !state.is_some_and(|kind| {
            !kind.is_empty()
                && "|Task|Pass|Choice|Wait|Succeed|Fail|Parallel|Map|"
                    .contains(&format!("|{kind}|"))
        }) {
            return Err(format!("State {name} has no valid Type."));
        }
    }
    Ok(())
}
