//! Validate and measure AttributeValues together, including stored items.
//! Size counts decoded data and container overhead, excluding wire encoding.
//! https://docs.aws.amazon.com/amazondynamodb/latest/developerguide/CapacityUnitCalculations.html
use super::{Error, Result};
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig},
};
use serde_json::Value;
use std::collections::BTreeSet;
use tenka_sim_rules::dynamodb::decimal;

const DECODE: GeneralPurpose = GeneralPurpose::new(
    &alphabet::STANDARD,
    GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
);

fn bad(message: impl Into<String>) -> Error {
    Error("ValidationException", message.into())
}
fn binary(text: &str) -> Option<Vec<u8>> {
    DECODE.decode(text.replace(['\r', '\n'], "")).ok()
}

fn set_size(kind: &str, raw: &Value) -> Result<i64> {
    let members = raw
        .as_array()
        .filter(|a| !a.is_empty())
        .ok_or_else(|| bad(format!("{kind} attribute values must be non-empty arrays.")))?;
    let mut seen = BTreeSet::new();
    let mut size = 0;
    for value in members {
        let text = value
            .as_str()
            .ok_or_else(|| bad(format!("{kind} elements must be strings.")))?;
        let key = match kind {
            "NS" => {
                let (n, bytes) =
                    decimal(text).ok_or_else(|| bad(format!("Invalid number in NS: {text}")))?;
                size += bytes;
                n.into_bytes()
            }
            "BS" => {
                let bytes = binary(text).ok_or_else(|| bad("Invalid base64 in BS element."))?;
                size += bytes.len() as i64;
                bytes
            }
            _ => {
                size += text.len() as i64;
                text.as_bytes().to_vec()
            }
        };
        if !seen.insert(key) {
            return Err(bad(format!("{kind} elements must have unique values.")));
        }
    }
    Ok(size)
}

fn measure(value: &Value, depth: usize) -> Result<i64> {
    if depth > 32 {
        return Err(bad(
            "Attribute values nest deeper than the supported 32 levels.",
        ));
    }
    let (kind, raw) = value
        .as_object()
        .filter(|m| m.len() == 1)
        .and_then(|m| m.iter().next())
        .ok_or_else(|| bad("Each attribute value must be an object with exactly one type."))?;
    match kind.as_str() {
        "S" => raw
            .as_str()
            .map(|s| s.len() as i64)
            .ok_or_else(|| bad("S attribute values must be strings.")),
        "N" => {
            let text = raw
                .as_str()
                .ok_or_else(|| bad("N attribute values must be strings."))?;
            decimal(text)
                .map(|(_, size)| size)
                .ok_or_else(|| bad(format!("Invalid number: {text}")))
        }
        "B" => {
            let text = raw
                .as_str()
                .ok_or_else(|| bad("B attribute values must be base64 strings."))?;
            binary(text)
                .map(|b| b.len() as i64)
                .ok_or_else(|| bad("Invalid base64 in B attribute value."))
        }
        "BOOL" if raw.is_boolean() => Ok(1),
        "BOOL" => Err(bad("BOOL attribute values must be booleans.")),
        "NULL" if raw.as_bool() == Some(true) => Ok(1),
        "NULL" => Err(bad("NULL attribute values must be true.")),
        "SS" | "NS" | "BS" => set_size(kind, raw),
        "L" => {
            let list = raw
                .as_array()
                .ok_or_else(|| bad("L attribute values must be arrays."))?;
            let mut size = 3;
            for child in list {
                size += 1 + measure(child, depth + 1)?;
            }
            Ok(size)
        }
        "M" => {
            let map = raw
                .as_object()
                .ok_or_else(|| bad("M attribute values must be objects."))?;
            let mut size = 3;
            for (name, child) in map {
                size += 1 + name.len() as i64 + measure(child, depth + 1)?;
            }
            Ok(size)
        }
        _ => Err(bad(format!("Unsupported attribute type: {kind}"))),
    }
}

pub(crate) fn validate(value: &Value, depth: usize) -> Result<()> {
    measure(value, depth).map(|_| ())
}
pub(crate) fn item_size(item: &Value) -> Result<i64> {
    let fields = item
        .as_object()
        .filter(|f| !f.is_empty())
        .ok_or_else(|| bad("Item must not be empty"))?;
    let mut total = 0;
    for (name, value) in fields {
        total += name.len() as i64 + measure(value, 0)?;
    }
    Ok(total)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn semantic_size_counts_decoded_values_and_nested_names() {
        let item = json!({
            "名":{"M":{"a":{"L":[{"BOOL":false},{"NULL":true},{"S":"日"}]}}},
            "b":{"B":"AQI="},"c":{"NS":["123.000","1e2"]},
            "d":{"SS":["","a"]},"e":{"BS":["AA==","AQI="]}
        });
        // UTF-8 name + map + named member + list + three elements, then sets.
        assert_eq!(
            item_size(&item).unwrap(),
            3 + 3 + 2 + 3 + 3 + 5 + 4 + 2 + 5 + 1 + 3
        );
        assert_eq!(
            item_size(&json!({"k":{"S":"a".repeat((400<<10)-1)}})).unwrap(),
            400 << 10
        );
        let mut v = json!({"S":""});
        for _ in 0..32 {
            v = json!({"L":[v]});
        }
        validate(&v, 0).unwrap();
        assert_eq!(
            validate(&v, 1).unwrap_err().1,
            "Attribute values nest deeper than the supported 32 levels."
        );
    }

    #[test]
    fn membership_uses_typed_values_and_exact_errors() {
        for (v, message) in [
            (
                json!({"NS":["-0","0e3"]}),
                "NS elements must have unique values.",
            ),
            (
                json!({"NS":["1e2","100.0"]}),
                "NS elements must have unique values.",
            ),
            (
                json!({"BS":["AA==","AB=="]}),
                "BS elements must have unique values.",
            ),
            (
                json!({"SS":["x","x"]}),
                "SS elements must have unique values.",
            ),
            (
                json!({"NS":[]}),
                "NS attribute values must be non-empty arrays.",
            ),
            (json!({"M":{"x":{"N":"1e126"}}}), "Invalid number: 1e126"),
            (json!({"B":"A"}), "Invalid base64 in B attribute value."),
            (json!({"NULL":false}), "NULL attribute values must be true."),
            (
                json!({"S":"","N":"1"}),
                "Each attribute value must be an object with exactly one type.",
            ),
            (json!({"Z":true}), "Unsupported attribute type: Z"),
        ] {
            let Error(code, text) = validate(&v, 0).unwrap_err();
            assert_eq!(code, "ValidationException");
            assert_eq!(text, message);
        }
    }
}
