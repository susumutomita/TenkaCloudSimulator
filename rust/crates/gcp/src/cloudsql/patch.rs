//! Merge only the writable members of the reconstructed instance. Keep
//! duplicate keys visible until both levels of the patch have been checked.
use super::{Create, Error, Value, invalid};
use serde::de::{MapAccess, Visitor};
use serde_json::value::RawValue;
use std::{collections::BTreeSet, fmt};

#[derive(Clone, Copy)]
enum Scope {
    Instance,
    Settings,
    Labels,
    Window,
}
struct Merge<'a>(&'a mut Value, Scope);

pub(super) fn labels<'de, D: serde::Deserializer<'de>>(
    decoder: D,
) -> Result<std::collections::BTreeMap<String, String>, D::Error> {
    struct Labels;
    impl<'de> Visitor<'de> for Labels {
        type Value = std::collections::BTreeMap<String, String>;
        fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
            f.write_str("unique label names and string values")
        }
        fn visit_map<A: MapAccess<'de>>(self, mut input: A) -> Result<Self::Value, A::Error> {
            let mut result = Self::Value::new();
            while let Some((key, value)) = input.next_entry::<String, String>()? {
                if result.insert(key, value).is_some() {
                    return Err(serde::de::Error::custom("duplicate label"));
                }
            }
            Ok(result)
        }
    }
    decoder.deserialize_map(Labels)
}

impl<'de> Visitor<'de> for Merge<'_> {
    type Value = ();

    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("a Cloud SQL patch object")
    }

    fn visit_map<A: MapAccess<'de>>(self, mut input: A) -> Result<(), A::Error> {
        use serde::de::Error;
        let target = self
            .0
            .as_object_mut()
            .ok_or_else(|| A::Error::custom("expected object"))?;
        let mut seen = BTreeSet::new();
        while let Some((key, raw)) = input.next_entry::<String, &RawValue>()? {
            if !seen.insert(key.clone()) {
                return Err(A::Error::custom("duplicate field"));
            }
            let child = match (self.1, key.as_str()) {
                (Scope::Instance, "settings") => Some(Scope::Settings),
                (Scope::Settings, "userLabels") => Some(Scope::Labels),
                (Scope::Settings, "maintenanceWindow") => Some(Scope::Window),
                (Scope::Labels, _) | (Scope::Window, "kind" | "day" | "hour" | "updateTrack") => {
                    None
                }
                _ if target.contains_key(&key) => None,
                _ => return Err(A::Error::custom("unknown field")),
            };
            if raw.get() == "null" {
                target.remove(&key);
            } else if let Some(scope) = child {
                let slot = target.entry(key).or_insert_with(|| serde_json::json!({}));
                merge(slot, raw.get().as_bytes(), scope).map_err(A::Error::custom)?;
            } else {
                target.insert(
                    key,
                    serde_json::from_str(raw.get()).map_err(A::Error::custom)?,
                );
            }
        }
        Ok(())
    }
}

fn merge(document: &mut Value, bytes: &[u8], scope: Scope) -> serde_json::Result<()> {
    use serde::Deserializer;
    let mut decoder = serde_json::Deserializer::from_slice(bytes);
    decoder.deserialize_map(Merge(document, scope))?;
    decoder.end()
}

pub(super) fn apply(mut document: Value, bytes: &[u8]) -> Result<Create, Error> {
    merge(&mut document, bytes, Scope::Instance)
        .and_then(|()| serde_json::from_value(document))
        .map_err(|_| invalid("Unsupported or invalid instance configuration."))
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn explicit_null_removes_only_named_fields_before_typed_validation() {
        let original = json!({"name":"sample","settings":{"settingsVersion":"1",
            "storageAutoResizeLimit":"80","activationPolicy":"NEVER","deletionProtectionEnabled":true}});
        let next = apply(original.clone(),br#"{"settings":{"storageAutoResizeLimit":null,"activationPolicy":null,"deletionProtectionEnabled":null}}"#).unwrap();
        assert_eq!(next.name, "sample");
        assert_eq!(next.settings.settings_version, 1);
        assert_eq!(next.settings.storage_auto_resize_limit, 0);
        assert!(next.settings.activation_policy.is_empty());
        assert!(!next.settings.deletion_protection_enabled);
        for invalid in [
            r#"{"unknown":null}"#,
            r#"{"settings":{"unknown":null}}"#,
            r#"{"settings":{"activationPolicy":"NEVER","activationPolicy":null}}"#,
            r#"{"settings":{"storageAutoResizeLimit":null,"storageAutoResizeLimit":"60"}}"#,
            r#"{"settings":{},"settings":{}}"#,
            r#"{"settings":{"storageAutoResizeLimit":true}}"#,
            r#"{"settings":[]}"#,
            r#"{} {}"#,
        ] {
            assert!(apply(original.clone(), invalid.as_bytes()).is_err());
        }
    }
}
