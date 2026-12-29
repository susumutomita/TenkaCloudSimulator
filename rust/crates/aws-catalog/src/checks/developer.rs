//! Developer service checks on stored logical inputs. The caller supplies
//! the operation's modeled error code for each validation failure.
use crate::{
    dispatch::Fields,
    raw::{self, Fault, Raw},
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

pub(super) fn state_machine_definition(input: &Fields) -> Result<(), Fault> {
    let Some(Raw::String(text)) = input.get("definition") else {
        return Ok(());
    };
    let bytes = raw::normalize(text.as_bytes());
    let (start, states) = std::str::from_utf8(&bytes)
        .ok()
        .and_then(definition)
        .ok_or_else(|| Fault::invalid(INVALID))?;
    if !states.contains_key(&start) {
        return Err(Fault::invalid("StartAt must name a state in States."));
    }
    for (name, state) in states {
        // Match the original delimiter-based substring check exactly.
        if !state_type(state).is_some_and(|kind| {
            !kind.is_empty()
                && "|Task|Pass|Choice|Wait|Succeed|Fail|Parallel|Map|"
                    .contains(&format!("|{kind}|"))
        }) {
            return Err(Fault::invalid(format!("State {name} has no valid Type.")));
        }
    }
    Ok(())
}

pub(super) fn no_basic_auth(mut input: &Fields) -> Result<(), Fault> {
    loop {
        if input.contains_key("basicAuthCredentials") {
            return Err(Fault::invalid(
                "Basic-auth credentials are not stored by the simulator.",
            ));
        }
        if input.get("enableBasicAuth") == Some(&Raw::Bool(true)) {
            return Err(Fault::invalid(
                "Basic authentication requires hosting, which the simulator does not provide.",
            ));
        }
        match input.get("autoBranchCreationConfig") {
            Some(Raw::Object(nested)) => input = nested,
            _ => return Ok(()),
        }
    }
}

pub(super) fn connection_provider(input: &Fields) -> Result<(), Fault> {
    if input.contains_key("ProviderType") == input.contains_key("HostArn") {
        return Err(Fault::invalid(
            "Specify exactly one of ProviderType or HostArn.",
        ));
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

    #[test]
    fn credentials_take_priority_and_nested_branch_settings_are_checked() {
        let mut settings = Fields::from([
            ("enableBasicAuth".into(), Raw::Bool(true)),
            ("basicAuthCredentials".into(), Raw::Null),
        ]);
        assert_eq!(
            no_basic_auth(&settings),
            Err(Fault::invalid(
                "Basic-auth credentials are not stored by the simulator."
            ))
        );
        settings.remove("basicAuthCredentials");
        let nested = Fields::from([("autoBranchCreationConfig".into(), Raw::Object(settings))]);
        assert_eq!(
            no_basic_auth(&nested),
            Err(Fault::invalid(
                "Basic authentication requires hosting, which the simulator does not provide."
            ))
        );
        assert!(
            no_basic_auth(&Fields::from([(
                "enableBasicAuth".into(),
                Raw::Bool(false)
            )]))
            .is_ok()
        );
    }

    #[test]
    fn provider_choice_depends_on_presence() {
        for provider in [true, false] {
            for host in [true, false] {
                let mut input = Fields::new();
                if provider {
                    input.insert("ProviderType".into(), Raw::String(String::new()));
                }
                if host {
                    input.insert("HostArn".into(), Raw::Null);
                }
                assert_eq!(connection_provider(&input).is_ok(), provider != host);
            }
        }
    }
}
