//! Definition validation for CreateStateMachine and UpdateStateMachine.
//! No state is executed here.
use crate::{
    dispatch::Fields,
    raw::{self, Fault, Raw},
    value::Failure,
};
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

pub(crate) fn state_machine_definition(fields: &Fields) -> Result<(), Failure> {
    // Shape validation handles required members. Updates may omit the definition.
    let Some(Raw::String(text)) = fields.get("definition") else {
        return Ok(());
    };
    let normalized = raw::normalize(text.as_bytes());
    let result = std::str::from_utf8(&normalized)
        .ok()
        .and_then(definition)
        .ok_or_else(|| INVALID.to_owned())
        .and_then(|(start, states)| {
            validate(
                states.contains_key(&start),
                states
                    .into_iter()
                    .map(|(name, state)| (name, state_type(state))),
            )
        });
    result.map_err(|message| Failure {
        fields: Fields::new(),
        fault: Fault::invalid(message),
        code: Some("InvalidDefinition".into()),
    })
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

#[cfg(test)]
mod tests {
    use super::*;

    fn validate(definition: &str) -> Result<(), Fault> {
        state_machine_definition(&Fields::from([(
            "definition".into(),
            Raw::String(definition.into()),
        )]))
        .map_err(|err| {
            assert_eq!(err.code.as_deref(), Some("InvalidDefinition"));
            err.fault
        })
    }

    #[test]
    fn definition_is_optional_but_complete_when_sent() {
        assert!(state_machine_definition(&Fields::new()).is_ok());
        for text in [
            "null",
            "[]",
            "{}",
            r#"{"StartAt":"A","States":{}}"#,
            r#"{"StartAt":3,"StartAt":"A","States":{"A":{"Type":"Pass"}}}"#,
            r#"{"StartAt":"A","States":{"A":{"Type":"Pass"}}}]"#,
            r#"{"StartAt":"A","States":{"A":{"Type":"Pass"}},"states":null}"#,
        ] {
            assert_eq!(validate(text), Err(Fault::invalid(INVALID)));
        }
        assert_eq!(
            validate(r#"{"StartAt":"x","States":{"A":false}}"#),
            Err(Fault::invalid("StartAt must name a state in States."))
        );
        for state in [
            "false",
            "null",
            "[]",
            r#"{"Type":"pass"}"#,
            r#"{"Type":1,"Type":"Task"}"#,
        ] {
            let definition = format!(r#"{{"StartAt":"A","States":{{"A":{state}}}}}"#);
            assert_eq!(
                validate(&definition),
                Err(Fault::invalid("State A has no valid Type."))
            );
        }
    }

    #[test]
    fn go_struct_fields_fold_and_repeated_maps_merge() {
        assert!(validate(r#"{"startAT":"A","StartAt":null,"States":{"A":{"type":"Task","Type":null}},"STATES":{"B":{"Type":"Fail"}}}"#).is_ok());
        assert!(validate(r#"{"StartAt":"A","States":{"A":false,"A":{"Type":"Pass"}}}"#).is_ok());
        for kind in [
            "Task",
            "Pass",
            "Choice",
            "Wait",
            "Succeed",
            "Fail",
            "Parallel",
            "Map",
            "Task|Pass",
        ] {
            let text = format!(r#"{{"StartAt":"s","States":{{"s":{{"Type":"{kind}"}}}}}}"#);
            assert!(validate(&text).is_ok());
        }
    }
}
