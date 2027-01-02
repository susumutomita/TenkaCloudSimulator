//! What a data store accepts as a resource.
use super::{
    Fields, Refusal, invalid,
    moment::{Precision, moment},
    search,
    types::{self, Type},
};
use http::StatusCode;
use tenka_sim_aws_catalog::raw::{Raw, unique_object};

/// A resource as it is stored, which is also how it is read and exported. The
/// digits of its version do not count.
pub const STORED_BYTES: usize = 32 << 10;
/// A request body or an import line may be twice as long, so whatever a data
/// store returns can be sent back.
pub const SENT_BYTES: usize = 2 * STORED_BYTES;

type Checked = Result<(), Refusal>;

/// One JSON resource of a served type, and the name of that type.
pub fn decode(data: &[u8]) -> Result<(&'static str, Fields), Refusal> {
    if data.len() > SENT_BYTES {
        return Err(Refusal::new(
            StatusCode::PAYLOAD_TOO_LARGE,
            "too-long",
            format!("The simulator reads a resource of at most {SENT_BYTES} bytes."),
        ));
    }
    let Some(resource) = unique_object(data) else {
        return Err(invalid(
            "invalid",
            "The resource must be one JSON object in UTF-8 without repeated members.",
        ));
    };
    let resource = Raw::Object(resource);
    if let Some(at) = empty(&resource, "") {
        return Err(invalid(
            "invalid",
            format!(
                "{at} is null, empty or holds control characters, which FHIR JSON does not allow."
            ),
        ));
    }
    let Raw::Object(fields) = &resource else {
        unreachable!("an object was read");
    };
    let Some(kind) = search::served(text(fields.get("resourceType"))) else {
        return Err(invalid(
            "not-supported",
            format!(
                "resourceType must be one the simulator serves: {}.",
                search::names()
            ),
        ));
    };
    check(kind, &resource, kind)?;
    let Raw::Object(fields) = resource else {
        unreachable!("an object was read");
    };
    Ok((kind, fields))
}

pub fn text(value: Option<&Raw>) -> &str {
    match value {
        Some(Raw::String(text)) => text,
        _ => "",
    }
}

fn member(at: &str, name: &str) -> String {
    if at.is_empty() {
        name.into()
    } else {
        format!("{at}.{name}")
    }
}

/// The first value that breaks the JSON rules of FHIR: nothing is empty, and
/// null stands only in lists.
fn empty(value: &Raw, at: &str) -> Option<String> {
    let sound = match value {
        Raw::String(text) => {
            !text.trim().is_empty()
                && !text
                    .chars()
                    .any(|c| c < ' ' && !matches!(c, '\t' | '\n' | '\r'))
        }
        Raw::Array(items) => {
            let found = items
                .iter()
                .enumerate()
                .filter(|(_, item)| !matches!(item, Raw::Null))
                .find_map(|(i, item)| empty(item, &format!("{at}[{i}]")));
            if found.is_some() {
                return found;
            }
            !items.is_empty()
        }
        Raw::Object(fields) => {
            let found = fields
                .iter()
                .find_map(|(name, value)| empty(value, &member(at, name)));
            if found.is_some() {
                return found;
            }
            !fields.is_empty()
        }
        Raw::Bool(_) | Raw::Number(_) => true,
        Raw::Null | Raw::InvalidUtf8 | Raw::Deferred(_) => false,
    };
    (!sound).then(|| at.to_owned())
}

/// Letters, digits, hyphens and dots, as in an id.
pub fn is_id(text: &str) -> bool {
    (1..=64).contains(&text.len())
        && text
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'-'))
}

fn blank(c: char) -> bool {
    matches!(c, ' ' | '\t' | '\n' | '\x0c' | '\r')
}

fn clock(text: &str) -> bool {
    // A time has the form of the clock in a dateTime with two-digit hours.
    text.as_bytes().get(2) == Some(&b':')
        && moment(&format!("2000-01-01T{text}"))
            .is_some_and(|at| at.precision == Precision::Second && !at.zoned)
}

/// Whether the value is one of a primitive type, or nothing for another type.
fn primitive(kind: &str, value: &Raw) -> Option<bool> {
    let text = match value {
        Raw::String(text) => Some(text.as_str()),
        _ => None,
    };
    let fits = |valid: fn(&str) -> bool| text.is_some_and(valid);
    Some(match kind {
        "boolean" => matches!(value, Raw::Bool(_)),
        "decimal" => matches!(value, Raw::Number(_)),
        "string" => text.is_some(),
        "id" => fits(is_id),
        "code" => fits(|text| {
            text.split(' ')
                .all(|word| !word.is_empty() && !word.contains(blank))
        }),
        "uri" => fits(|text| !text.is_empty() && !text.contains(blank)),
        "time" => fits(clock),
        "date" => fits(|text| moment(text).is_some_and(|at| at.precision <= Precision::Day)),
        "dateTime" => fits(|text| moment(text).is_some_and(|at| at.stored())),
        "instant" => {
            fits(|text| moment(text).is_some_and(|at| at.stored() && at.precision > Precision::Day))
        }
        "integer" => match value {
            // No exponent, no fraction and no negative zero.
            Raw::Number(number) => number
                .parse::<i32>()
                .is_ok_and(|parsed| parsed.to_string() == *number),
            _ => false,
        },
        _ => return None,
    })
}

/// Compare a value with the table of its type.
fn check(kind: &str, value: &Raw, at: &str) -> Checked {
    if let Some(valid) = primitive(kind, value) {
        return if valid {
            Ok(())
        } else {
            Err(invalid("value", format!("{at} is not a FHIR {kind}.")))
        };
    }
    let (Raw::Object(object), Some(table)) = (value, types::of(kind)) else {
        return Err(invalid(
            "structure",
            format!("{at} must be a JSON object of type {kind}."),
        ));
    };
    let Type::Table(elements) = table else {
        return Ok(());
    };
    let mut chosen = std::collections::BTreeMap::new();
    for (name, value) in object {
        let plain = name.strip_prefix('_');
        let element = elements.get(plain.unwrap_or(name));
        let Some(element) = element
            .filter(|element| plain.is_none() || primitive(element.kind, &Raw::Null).is_some())
        else {
            return Err(invalid(
                "structure",
                format!("{at}.{name} is not an R4 element that the simulator accepts."),
            ));
        };
        if plain.is_some() {
            // The id and extensions of a primitive value.
            continue;
        }
        if !element.choice.is_empty()
            && let Some(other) = chosen.insert(element.choice, name)
        {
            return Err(invalid(
                "structure",
                format!(
                    "{at}.{name} and {at}.{other} are alternatives of {}; only one may be present.",
                    element.choice
                ),
            ));
        }
        match value {
            Raw::Array(items) if element.list => {
                for (i, item) in items.iter().enumerate() {
                    allowed(element, item, &format!("{at}.{name}[{i}]"))?;
                }
            }
            Raw::Array(_) => {
                return Err(invalid(
                    "structure",
                    format!("{at}.{name} must not be a list."),
                ));
            }
            _ if element.list => {
                return Err(invalid("structure", format!("{at}.{name} must be a list.")));
            }
            _ => allowed(element, value, &format!("{at}.{name}"))?,
        }
    }
    let absent = elements
        .iter()
        .find(|(name, element)| element.required && !object.contains_key(*name));
    match absent {
        Some((name, _)) => Err(invalid("required", format!("{at}.{name} is required."))),
        None => Ok(()),
    }
}

fn allowed(element: &types::Element, value: &Raw, at: &str) -> Checked {
    check(element.kind, value, at)?;
    if element.codes.is_empty() || element.codes.contains(&text(Some(value))) {
        return Ok(());
    }
    Err(invalid(
        "code-invalid",
        format!("{at} must be one of {}.", element.codes.join(", ")),
    ))
}
