use super::{Fields, Raw};
use serde_json::{Number, Value};

pub(super) fn projected(fields: &Fields) -> Value {
    Value::Object(
        fields
            .iter()
            .map(|(k, v)| (k.clone(), project(v)))
            .collect(),
    )
}

fn project(value: &Raw) -> Value {
    match value {
        Raw::Bool(v) => Value::Bool(*v),
        Raw::String(v) => Value::String(v.clone()),
        Raw::Number(n) => {
            // Prefer exact integers. Decimal points and exponent notation
            // designate floating-point values in the XML formatter.
            if n != "-0"
                && let Ok(i) = n.parse::<i64>()
            {
                return Value::Number(i.into());
            }
            n.parse::<f64>()
                .ok()
                .and_then(Number::from_f64)
                .map_or(Value::Null, Value::Number)
        }
        Raw::Object(fields) => projected(fields),
        Raw::Array(items) => Value::Array(items.iter().map(project).collect()),
        Raw::Null | Raw::InvalidUtf8 | Raw::Deferred(_) => Value::Null,
    }
}

// The header binding uses fmt.Sprint, including its slice and map spelling.
pub(crate) fn header(value: &Raw) -> String {
    match value {
        Raw::Null => "<nil>".into(),
        Raw::String(s) | Raw::Number(s) => s.clone(),
        Raw::Bool(b) => b.to_string(),
        Raw::Array(values) => format!(
            "[{}]",
            values.iter().map(header).collect::<Vec<_>>().join(" ")
        ),
        Raw::Object(fields) => format!(
            "map[{}]",
            fields
                .iter()
                .map(|(k, v)| format!("{k}:{}", header(v)))
                .collect::<Vec<_>>()
                .join(" ")
        ),
        Raw::InvalidUtf8 | Raw::Deferred(_) => String::new(),
    }
}
