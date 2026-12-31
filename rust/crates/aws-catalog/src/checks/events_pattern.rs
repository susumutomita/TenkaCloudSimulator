//! Validate stored archive definitions only. No pattern matching or dispatch.
use crate::{
    dispatch::Fields,
    raw::{self, Fault, Raw},
    value::Failure,
};

const LIMIT: usize = 2048;
const MAX_VALUES: usize = 100;
const MAX_DEPTH: usize = 10;
const MAX_NUMBER: i64 = 1 << 53;
type Checked = Result<(), Failure>;

fn invalid(detail: impl AsRef<str>) -> Failure {
    Failure {
        fault: Fault::invalid(format!("Event pattern is not valid: {}", detail.as_ref())),
        code: Some("InvalidEventPatternException".into()),
        fields: Fields::new(),
    }
}

pub(super) fn archive(input: &Fields) -> Checked {
    let Some(Raw::String(pattern)) = input.get("EventPattern") else {
        return Ok(());
    };
    if pattern.len() > LIMIT {
        return Err(invalid(format!(
            "the pattern is longer than {LIMIT} characters."
        )));
    }
    let malformed = || invalid("it is not a single JSON object.");
    // The embedded document must end at EOF, unlike the outer protocol decoder.
    serde_json::from_str::<&serde_json::value::RawValue>(pattern).map_err(|_| malformed())?;
    let doc = raw::json_object(pattern.as_bytes()).map_err(|_| malformed())?;
    object(&doc, 1)
}

fn object(doc: &Fields, depth: usize) -> Checked {
    if doc.is_empty() {
        return Err(invalid("an object needs at least one field."));
    }
    if depth > MAX_DEPTH {
        return Err(invalid(format!(
            "objects are nested deeper than {MAX_DEPTH} levels."
        )));
    }
    for (key, value) in doc {
        if key.starts_with('$') {
            return Err(invalid(format!(
                "the operator {key:?} is not supported by the simulator."
            )));
        }
        match value {
            Raw::Object(nested) => object(nested, depth + 1)?,
            Raw::Array(values) => {
                if !(1..=MAX_VALUES).contains(&values.len()) {
                    return Err(invalid(format!(
                        "the array of {key:?} needs 1 to {MAX_VALUES} values."
                    )));
                }
                for v in values {
                    matcher(key, v)?;
                }
            }
            _ => {
                return Err(invalid(format!(
                    "the value of {key:?} must be an array or an object."
                )));
            }
        }
    }
    Ok(())
}

fn number(v: &Raw) -> bool {
    let Raw::Number(s) = v else { return false };
    if s.contains(['.', 'e', 'E']) {
        s.parse::<f64>().is_ok_and(|n| n.abs() <= MAX_NUMBER as f64)
    } else {
        s.parse::<i64>()
            .is_ok_and(|n| (-MAX_NUMBER..=MAX_NUMBER).contains(&n))
    }
}

fn matcher(key: &str, v: &Raw) -> Checked {
    match v {
        Raw::String(_) | Raw::Null | Raw::Bool(_) => Ok(()),
        Raw::Number(_) if number(v) => Ok(()),
        Raw::Number(_) => Err(invalid(format!(
            "the number in {key:?} is outside +/-2^53 and is not supported."
        ))),
        Raw::Object(map) if map.len() == 1 => {
            let (op, arg) = map.first_key_value().unwrap();
            match op.as_str() {
                "prefix" | "suffix" | "equals-ignore-case" if matches!(arg, Raw::String(_)) => {
                    Ok(())
                }
                "prefix" | "suffix" | "equals-ignore-case" => Err(invalid(format!(
                    "{op:?} of {key:?} needs a string; its nested forms are not supported by the simulator."
                ))),
                "exists" if matches!(arg, Raw::Bool(_)) => Ok(()),
                "exists" => Err(invalid(format!("{op:?} of {key:?} needs true or false."))),
                "anything-but" => anything_but(key, arg),
                "numeric" => numeric(key, arg),
                _ => Err(invalid(format!(
                    "the operator {op:?} of {key:?} is not supported by the simulator."
                ))),
            }
        }
        Raw::Object(_) => Err(invalid(format!(
            "a matcher of {key:?} must have exactly one operator."
        ))),
        _ => Err(invalid(format!("a value of {key:?} is not supported."))),
    }
}

fn anything_but(key: &str, arg: &Raw) -> Checked {
    let items = match arg {
        Raw::Array(a) => a.as_slice(),
        _ => std::slice::from_ref(arg),
    };
    if !(1..=MAX_VALUES).contains(&items.len()) {
        return Err(invalid(format!(
            r#""anything-but" of {key:?} needs 1 to {MAX_VALUES} values."#
        )));
    }
    let mut strings = false;
    let mut numbers = false;
    for v in items {
        match v {
            Raw::String(_) => strings = true,
            Raw::Number(_) if number(v) => numbers = true,
            Raw::Number(_) => {
                return Err(invalid(format!(
                    r#"a number of "anything-but" in {key:?} is outside +/-2^53."#
                )));
            }
            _ => {
                return Err(invalid(format!(
                    r#""anything-but" of {key:?} takes strings or numbers; its nested forms are not supported by the simulator."#
                )));
            }
        }
    }
    if strings && numbers {
        return Err(invalid(format!(
            r#""anything-but" of {key:?} must not mix strings and numbers."#
        )));
    }
    Ok(())
}

fn numeric(key: &str, arg: &Raw) -> Checked {
    let items = match arg {
        Raw::Array(a) if matches!(a.len(), 2 | 4) => a,
        _ => {
            return Err(invalid(format!(
                r#""numeric" of {key:?} needs [operator, number] or two such pairs."#
            )));
        }
    };
    for pair in items.as_chunks::<2>().0 {
        if !matches!(&pair[0],Raw::String(op) if matches!(op.as_str(),"="|"<"|"<="|">"|">="))
            || !number(&pair[1])
        {
            return Err(invalid(format!(
                r#""numeric" of {key:?} has an unsupported operator or number."#
            )));
        }
    }
    if items.len() == 4
        && !(matches!(&items[0],Raw::String(op) if matches!(op.as_str(),">"|">="))
            && matches!(&items[2],Raw::String(op) if matches!(op.as_str(),"<"|"<=")))
    {
        return Err(invalid(format!(
            "a numeric range of {key:?} must be a lower bound (> or >=) and then an upper bound (< or <=)."
        )));
    }
    Ok(())
}

#[test]
fn events_archive_metadata() {
    let mut input = Fields::new();
    assert!(archive(&input).is_ok());
    let pattern = serde_json::json!({"source":["orders"],"detail":{"price":[{"numeric":[">=",10,"<",50]}],"status":[{"anything-but":["cancelled","closed"]}],"code":[{"prefix":"A"}],"paid":[true],"receipt":[{"exists":true}]}});
    input.insert("EventPattern".into(), Raw::String(pattern.to_string()));
    assert!(archive(&input).is_ok());
}
