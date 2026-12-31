//! Merge only the writable members of the reconstructed instance. Keep
//! duplicate keys visible until both levels of the patch have been checked.
use super::{Create, Error, Value, invalid};
use serde::de::{MapAccess, Visitor};
use serde_json::value::RawValue;
use std::{collections::BTreeSet, fmt};

struct Merge<'a>(&'a mut Value);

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
            let slot = target
                .get_mut(&key)
                .ok_or_else(|| A::Error::custom("unknown field"))?;
            if !seen.insert(key.clone()) {
                return Err(A::Error::custom("duplicate field"));
            }
            if raw.get() == "null" {
                target.remove(&key);
            } else if slot.is_object() {
                merge(slot, raw.get().as_bytes()).map_err(A::Error::custom)?;
            } else {
                *slot = serde_json::from_str(raw.get()).map_err(A::Error::custom)?;
            }
        }
        Ok(())
    }
}

fn merge(document: &mut Value, bytes: &[u8]) -> serde_json::Result<()> {
    use serde::Deserializer;
    let mut decoder = serde_json::Deserializer::from_slice(bytes);
    decoder.deserialize_map(Merge(document))?;
    decoder.end()
}

pub(super) fn apply(mut document: Value, bytes: &[u8]) -> Result<Create, Error> {
    merge(&mut document, bytes)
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
