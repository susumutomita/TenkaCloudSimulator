//! Data types and data values of properties.
use super::{fields, internal, invalid, items, object, plain, text};
use tenka_sim_aws_catalog::{attach::Checked, dispatch::Fields, raw::Raw};

const MAX_DEPTH: usize = 8;
const MEMBERS: [(&str, &str); 8] = [
    ("STRING", "stringValue"),
    ("LONG", "longValue"),
    ("BOOLEAN", "booleanValue"),
    ("INTEGER", "integerValue"),
    ("DOUBLE", "doubleValue"),
    ("LIST", "listValue"),
    ("MAP", "mapValue"),
    ("RELATIONSHIP", "relationshipValue"),
];

/// The target of a relationship, which must exist when its value is stored.
#[derive(Debug, PartialEq)]
pub(super) struct Target {
    pub entity: String,
    pub component: String,
    pub at: String,
}

/// Check a data type. A LIST or MAP without a nested type takes elements of
/// every type.
pub(super) fn check_type(data_type: &Fields, at: &str, depth: usize) -> Checked {
    if depth > MAX_DEPTH {
        return Err(invalid(format!(
            "{at} nests data types deeper than the simulator's {MAX_DEPTH} levels."
        )));
    }
    let of = Type::of(data_type);
    if let Some(nested) = of.nested {
        if !matches!(of.kind, "LIST" | "MAP") {
            return Err(invalid(format!(
                "{at}.nestedType applies only to LIST and MAP."
            )));
        }
        check_type(nested, &format!("{at}.nestedType"), depth + 1)?;
    }
    if data_type.contains_key("relationship") && of.kind != "RELATIONSHIP" {
        return Err(invalid(format!(
            "{at}.relationship applies only to RELATIONSHIP."
        )));
    }
    plain(
        text(data_type, "unitOfMeasure"),
        &format!("{at}.unitOfMeasure"),
    )?;
    let element = Type { allowed: &[], ..of };
    for (index, value) in of.allowed.iter().enumerate() {
        let at = format!("{at}.allowedValues[{index}]");
        element.check(value, &at, &mut Vec::new())?;
    }
    Ok(())
}

#[derive(Clone, Copy)]
pub(super) struct Type<'a> {
    kind: &'a str,
    nested: Option<&'a Fields>,
    allowed: &'a [Raw],
}
impl<'a> Type<'a> {
    pub(super) fn of(data_type: &'a Fields) -> Self {
        Self {
            kind: text(data_type, "type"),
            nested: fields(data_type, "nestedType"),
            allowed: items(data_type, "allowedValues"),
        }
    }

    /// The type of an element whose collection has no nested type.
    fn guess(value: &Raw) -> Self {
        let member = match value {
            Raw::Object(value) if value.len() == 1 => value.keys().next(),
            _ => None,
        };
        let known = member.and_then(|member| MEMBERS.iter().find(|(_, known)| known == member));
        Self {
            kind: known.map_or("STRING", |(kind, _)| kind),
            nested: None,
            allowed: &[],
        }
    }

    fn element(&self, value: &'a Raw) -> Type<'a> {
        self.nested.map_or_else(|| Type::guess(value), Type::of)
    }

    /// Check a value against this type and note the targets of its
    /// relationships.
    pub(super) fn check(&self, value: &'a Raw, at: &str, targets: &mut Vec<Target>) -> Checked {
        let Some((member, held)) = (match value {
            Raw::Object(value) if value.len() == 1 => value.iter().next(),
            _ => None,
        }) else {
            return Err(invalid(format!("{at} must set exactly one value member.")));
        };
        if member == "expression" {
            return Err(invalid(format!(
                "{at}: parameter expressions are not evaluated by the simulator."
            )));
        }
        let kind = self.kind;
        let wanted = MEMBERS.iter().find(|(known, _)| *known == kind);
        let wanted = wanted.map_or("", |(_, member)| member);
        if member != wanted {
            return Err(invalid(format!(
                "{at} must be a {wanted} for data type {kind}."
            )));
        }
        match (kind, held) {
            ("STRING", Raw::String(text)) => plain(text, at)?,
            ("INTEGER" | "LONG", held) => {
                let number = match held {
                    Raw::Number(number) => number.parse::<i64>().ok(),
                    _ => None,
                };
                if !number.is_some_and(|n| kind == "LONG" || i32::try_from(n).is_ok()) {
                    return Err(invalid(format!(
                        "{at} must be an integer in the range of {kind}."
                    )));
                }
            }
            ("LIST", Raw::Array(items)) => {
                for (index, item) in items.iter().enumerate() {
                    let at = format!("{at}[{index}]");
                    self.element(item).check(item, &at, targets)?;
                }
            }
            ("MAP", Raw::Object(items)) => {
                for (key, item) in items {
                    plain(key, &format!("{at} key"))?;
                    let at = format!("{at}.{key}");
                    self.element(item).check(item, &at, targets)?;
                }
            }
            ("RELATIONSHIP", held) => {
                let target = object(held)?;
                let entity = text(target, "targetEntityId");
                if entity.is_empty() {
                    return Err(invalid(format!("{at}.targetEntityId is required.")));
                }
                targets.push(Target {
                    entity: entity.into(),
                    component: text(target, "targetComponentName").into(),
                    at: at.into(),
                });
            }
            ("BOOLEAN", Raw::Bool(_)) | ("DOUBLE", Raw::Number(_)) => {}
            _ => return Err(internal()),
        }
        if !self.allowed.is_empty() && !self.allowed.contains(value) {
            return Err(invalid(format!(
                "{at} is not one of the allowed values of its data type."
            )));
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tenka_sim_aws_catalog::raw::json_object;

    fn read(json: &str) -> Fields {
        json_object(json.as_bytes()).unwrap()
    }
    fn refusal(data_type: &str, value: &str) -> Option<String> {
        let (data_type, value) = (read(data_type), Raw::Object(read(value)));
        let checked = Type::of(&data_type).check(&value, "v", &mut Vec::new());
        checked.err().map(|failure| failure.fault.message)
    }

    #[test]
    fn values_fit_their_type() {
        for (data_type, value, why) in [
            (
                r#"{"type":"LONG"}"#,
                r#"{"longValue":9223372036854775807}"#,
                None,
            ),
            (
                r#"{"type":"INTEGER"}"#,
                r#"{"integerValue":2147483648}"#,
                Some("v must be an integer in the range of INTEGER."),
            ),
            (
                r#"{"type":"LIST","nestedType":{"type":"STRING","allowedValues":[{"stringValue":"a"}]}}"#,
                r#"{"listValue":[{"stringValue":"a"},{"stringValue":"b"}]}"#,
                Some("v[1] is not one of the allowed values of its data type."),
            ),
            (
                r#"{"type":"MAP"}"#,
                r#"{"mapValue":{"a":{"longValue":1},"b":{"listValue":[{}]}}}"#,
                Some("v.b[0] must set exactly one value member."),
            ),
        ] {
            assert_eq!(refusal(data_type, value).as_deref(), why, "{value}");
        }
    }

    #[test]
    fn relationships_within_a_list_are_noted() {
        let data_type = read(r#"{"type":"LIST"}"#);
        let value = read(r#"{"listValue":[{"relationshipValue":{"targetEntityId":"e1"}}]}"#);
        let (value, mut targets) = (Raw::Object(value), Vec::new());
        Type::of(&data_type)
            .check(&value, "v", &mut targets)
            .unwrap();
        let target = Target {
            entity: "e1".into(),
            component: String::new(),
            at: "v[0]".into(),
        };
        assert_eq!(targets, [target]);
    }
}
