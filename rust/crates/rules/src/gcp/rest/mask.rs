//! Validate Google update masks against the service's writable fields before
//! changing a copy. A missing source member clears just that member.
use super::{Refusal, invalid};
use alloc::{collections::BTreeMap, format, string::String};

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Field<T> {
    Value(T),
    Message(BTreeMap<String, T>),
}

pub type Message<T> = BTreeMap<String, Field<T>>;

fn camel(path: &str) -> String {
    let mut parts = path.trim().split('_');
    let mut name = String::from(parts.next().unwrap_or_default());
    for part in parts {
        let mut chars = part.chars();
        if let Some(first) = chars.next() {
            name.push(first.to_ascii_uppercase());
            name.push_str(chars.as_str());
        }
    }
    name
}

/// Values such as labels are atomic. Only declared message fields may
/// be changed one level down. Unknown persisted members survive the merge.
pub fn merge<T: Clone>(
    mask: &str,
    fields: &[(&str, &[&str])],
    stored: &Message<T>,
    given: &Message<T>,
) -> Result<Message<T>, Refusal<'static>> {
    if mask.is_empty() || mask.split(',').take(33).count() > 32 {
        return Err(invalid(
            "updateMask must name the fields to change, at most 32.",
        ));
    }
    let mut result = stored.clone();
    for path in mask.split(',') {
        if path.len() > 128 {
            return Err(invalid("updateMask holds a path that is too long."));
        }
        let name = camel(path);
        let mut parts = name.splitn(2, '.');
        let top = parts.next().unwrap_or_default();
        let Some((_, children)) = fields.iter().find(|(key, _)| *key == top) else {
            let allowed = fields
                .iter()
                .map(|(key, _)| *key)
                .collect::<alloc::vec::Vec<_>>()
                .join(", ");
            return Err(invalid(format!(
                "updateMask: {path:.64} cannot be changed. The fields that can are {allowed}."
            )));
        };
        let Some(child) = parts.next() else {
            if let Some(value) = given.get(top) {
                result.insert(name, value.clone());
            } else {
                result.remove(top);
            }
            continue;
        };
        if child.is_empty() || !children.contains(&child) {
            return Err(invalid(format!(
                "updateMask: {path:.64} does not name a field."
            )));
        }
        let source = match given.get(top) {
            Some(Field::Message(m)) => m.get(child),
            None => None,
            _ => return Err(invalid("Expected a message.")),
        };
        if source.is_none() && !result.contains_key(top) {
            continue;
        }
        let Field::Message(target) = result
            .entry(top.into())
            .or_insert_with(|| Field::Message(BTreeMap::new()))
        else {
            return Err(invalid("Expected a message."));
        };
        if let Some(value) = source {
            target.insert(child.into(), value.clone());
        } else {
            target.remove(child);
        }
    }
    Ok(result)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn only_named_fields_change() {
        let fields: &[(&str, &[&str])] = &[
            ("timeLeft", &[]),
            ("labels", &[]),
            ("inner", &["a", "b"]),
            ("none", &["a", "b"]),
        ];
        let saved = Message::from([
            ("fixed".into(), Field::Value(1)),
            ("labels".into(), Field::Value(9)),
            (
                "inner".into(),
                Field::Message(BTreeMap::from([("a".into(), 1), ("b".into(), 2)])),
            ),
        ]);
        let given = Message::from([
            ("timeLeft".into(), Field::Value(1500)),
            (
                "inner".into(),
                Field::Message(BTreeMap::from([("a".into(), 5)])),
            ),
        ]);
        let apply = |mask| merge(mask, fields, &saved, &given);
        let updated = apply("time_left,inner.a").unwrap();
        assert_eq!(updated["fixed"], saved["fixed"]);
        assert_eq!(updated["timeLeft"], given["timeLeft"]);
        assert_eq!(
            updated["inner"],
            Field::Message(BTreeMap::from([("a".into(), 5), ("b".into(), 2)]))
        );
        let cleared = apply("labels,inner.b").unwrap();
        assert!(!cleared.contains_key("labels"));
        assert_eq!(
            cleared["inner"],
            Field::Message(BTreeMap::from([("a".into(), 1)]))
        );
        assert_eq!(apply("inner").unwrap()["inner"], given["inner"]);
        assert_eq!(apply("none.b").unwrap(), saved);
        for bad in [
            "fixed",
            "",
            "inner.c",
            "labels.k",
            "timeLeft.",
            "inner.",
            "inner.a,fixed",
        ] {
            assert_eq!(apply(bad).unwrap_err().code, 400);
        }
    }
}
