//! The filters of a list request. The values of one filter are alternatives,
//! and every filter must match.
use super::{invalid, printed};
use tenka_sim_aws_catalog::{
    attach::Input,
    dispatch::Fields,
    raw::Raw,
    value::{Canonical, Failure},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) struct Keys {
    pub times: &'static [&'static str],
    pub texts: &'static [&'static str],
    pub numbers: &'static [&'static str],
}

pub(super) struct Condition<'a> {
    pub key: &'a str,
    after: Option<OffsetDateTime>,
    before: Option<OffsetDateTime>,
    texts: Vec<&'a str>,
    numbers: Vec<i64>,
}

type Members = std::collections::BTreeMap<String, Canonical>;

fn object<'a>(fields: &'a Members, member: &str) -> Option<&'a Members> {
    match fields.get(member) {
        Some(Canonical::Object(fields)) => Some(fields),
        _ => None,
    }
}
fn time(fields: &Members, member: &str) -> Option<OffsetDateTime> {
    match fields.get(member) {
        Some(Canonical::Timestamp(time)) => Some(*time),
        _ => None,
    }
}
fn array<'a>(fields: &'a Members, member: &str) -> &'a [Canonical] {
    match fields.get(member) {
        Some(Canonical::Array(items)) => items,
        _ => &[],
    }
}

pub(super) fn conditions<'a>(input: &'a Input, keys: &Keys) -> Result<Vec<Condition<'a>>, Failure> {
    let none = const { &Members::new() };
    array(input, "filters")
        .iter()
        .map(|filter| {
            let Canonical::Object(filter) = filter else {
                return Err(invalid("A filter is an object."));
            };
            let key = match filter.get("key") {
                Some(Canonical::String(key)) => key.as_str(),
                _ => "",
            };
            let condition = object(filter, "condition").unwrap_or(none);
            let (after, before) = (time(condition, "after"), time(condition, "before"));
            let equals = object(condition, "equals");
            let timed = after.is_some() || before.is_some();
            let mut found = Condition {
                key,
                after,
                before,
                texts: Vec::new(),
                numbers: Vec::new(),
            };
            if keys.times.contains(&key) {
                if equals.is_some() || !timed {
                    return Err(invalid(format!(
                        "The {key} filter takes an after or before time."
                    )));
                }
                return Ok(found);
            }
            let text = keys.texts.contains(&key);
            if !text && !keys.numbers.contains(&key) {
                return Err(invalid(format!(
                    "{key} is not a filter key of this operation."
                )));
            }
            let Some(equals) = equals.filter(|_| !timed) else {
                return Err(invalid(format!("The {key} filter takes equals values.")));
            };
            for value in array(equals, "stringValues")
                .iter()
                .chain(array(equals, "integerValues"))
            {
                match value {
                    Canonical::String(text) => found.texts.push(text),
                    Canonical::Integer(number) => found.numbers.push(*number),
                    _ => {}
                }
            }
            let (right, wrong) = if text {
                (found.texts.len(), found.numbers.len())
            } else {
                (found.numbers.len(), found.texts.len())
            };
            if right == 0 || wrong > 0 {
                return Err(invalid(format!(
                    "The {key} filter has the wrong kind of equals values."
                )));
            }
            Ok(found)
        })
        .collect()
}

/// A stored time, or none when the member holds no time.
pub(super) fn stored_time(document: &Fields, member: &str) -> Option<OffsetDateTime> {
    match document.get(member) {
        Some(Raw::String(time)) => OffsetDateTime::parse(time, &Rfc3339).ok(),
        _ => None,
    }
}

impl Condition<'_> {
    pub fn time(&self, at: Option<OffsetDateTime>) -> bool {
        at.is_some_and(|at| {
            self.after.is_none_or(|after| at > after)
                && self.before.is_none_or(|before| at < before)
        })
    }
    pub fn text(&self, value: Option<&Raw>) -> bool {
        self.texts.contains(&printed(value).as_str())
    }
    pub fn number(&self, value: Option<&Raw>) -> bool {
        printed(value)
            .parse()
            .is_ok_and(|number| self.numbers.contains(&number))
    }
}
