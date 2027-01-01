//! Document attributes, and the filter that selects documents by them.
use regex::Regex;
use std::sync::LazyLock;
use tenka_sim_aws_catalog::{
    attach::{Checked, Input, internal},
    dispatch::Fields,
    raw::{Fault, Raw},
    value::{Canonical, Failure, stamp},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

type Result<T> = std::result::Result<T, Failure>;

pub fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message).into()
}

/// Refuse control characters other than tab, line feed and carriage return,
/// so stored text never holds NUL and always reads back.
pub fn plain_text(value: &str, at: &str) -> Checked {
    if value
        .chars()
        .any(|c| c.is_ascii_control() && !matches!(c, '\t' | '\n' | '\r'))
    {
        return Err(invalid(format!(
            "{at} must not contain control characters."
        )));
    }
    Ok(())
}

/// The value members of the reserved attributes, from their descriptions on
/// the official "Document attributes" page.
pub fn reserved(name: &str) -> Option<&'static str> {
    Some(match name {
        "_authors" => "stringListValue",
        "_created_at" | "_last_updated_at" => "dateValue",
        "_view_count" => "longValue",
        "_category" | "_data_source_id" | "_data_source_type" | "_document_body"
        | "_document_id" | "_document_title" | "_file_type" | "_language_code" | "_source_uri"
        | "_version" => "stringValue",
        _ => return None,
    })
}

#[derive(Clone, Debug, PartialEq)]
pub enum Value {
    Text(String),
    List(Vec<String>),
    Long(i64),
    Date(OffsetDateTime),
}

impl Value {
    fn member(&self) -> &'static str {
        match self {
            Self::Text(_) => "stringValue",
            Self::List(_) => "stringListValue",
            Self::Long(_) => "longValue",
            Self::Date(_) => "dateValue",
        }
    }

    /// The decoder has checked that the union has exactly one member.
    fn parse(raw: Option<&Canonical>, at: &str) -> Result<Self> {
        let Some(Canonical::Object(union)) = raw else {
            return Err(internal());
        };
        match union.iter().next().map(|(_, value)| value) {
            Some(Canonical::String(text)) => {
                plain_text(text, &format!("{at}.stringValue"))?;
                Ok(Self::Text(text.clone()))
            }
            Some(Canonical::Array(items)) => items
                .iter()
                .enumerate()
                .map(|(i, item)| {
                    let Canonical::String(item) = item else {
                        return Err(internal());
                    };
                    plain_text(item, &format!("{at}.stringListValue[{i}]"))?;
                    Ok(item.clone())
                })
                .collect::<Result<_>>()
                .map(Self::List),
            Some(Canonical::Integer(number)) => Ok(Self::Long(*number)),
            Some(Canonical::Timestamp(time)) => {
                milliseconds(*time).map(Self::Date).ok_or_else(|| {
                    invalid(format!(
                        "{at}.dateValue must fall in the years 0001 to 9999 in UTC."
                    ))
                })
            }
            _ => Err(internal()),
        }
    }

    fn stored(&self) -> Raw {
        let text = |text: &String| Raw::String(text.clone());
        let value = match self {
            Self::Text(value) => text(value),
            Self::List(items) => Raw::Array(items.iter().map(text).collect()),
            Self::Long(number) => Raw::Number(number.to_string()),
            Self::Date(time) => Raw::String(stamp::format(*time)),
        };
        Raw::Object(Fields::from([(self.member().into(), value)]))
    }

    fn read(value: &Raw) -> Option<Self> {
        let Raw::Object(union) = value else {
            return None;
        };
        let (member, value) = union.iter().next()?;
        Some(match (member.as_str(), value) {
            ("stringValue", Raw::String(text)) => Self::Text(text.clone()),
            ("stringListValue", Raw::Array(items)) => Self::List(
                items
                    .iter()
                    .map(|item| match item {
                        Raw::String(text) => Some(text.clone()),
                        _ => None,
                    })
                    .collect::<Option<_>>()?,
            ),
            ("longValue", Raw::Number(number)) => Self::Long(number.parse().ok()?),
            ("dateValue", Raw::String(text)) => {
                Self::Date(OffsetDateTime::parse(text, &Rfc3339).ok()?)
            }
            _ => return None,
        })
    }
}

fn milliseconds(time: OffsetDateTime) -> Option<OffsetDateTime> {
    let nanos = time.unix_timestamp_nanos();
    let time =
        OffsetDateTime::from_unix_timestamp_nanos(nanos - nanos.rem_euclid(1_000_000)).ok()?;
    (1..=9999).contains(&time.year()).then_some(time)
}

#[derive(Clone, Debug, PartialEq)]
pub struct Attribute {
    pub name: String,
    pub value: Value,
}

/// Validate the attributes of one document.
pub fn parse(raw: Option<&Canonical>, at: &str) -> Result<Vec<Attribute>> {
    static URL: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^(https?|ftp|file)://([^\t\n\x0c\r ]*)$").unwrap());
    let Some(Canonical::Array(list)) = raw else {
        return Ok(Vec::new());
    };
    let mut out: Vec<Attribute> = Vec::with_capacity(list.len());
    for (i, item) in list.iter().enumerate() {
        let Canonical::Object(item) = item else {
            return Err(internal());
        };
        let name = canonical_text(item, "name");
        let at = format!("{at}[{i}]");
        if out.iter().any(|earlier| earlier.name == name) {
            return Err(invalid(format!("{at} repeats the attribute name {name}.")));
        }
        let value = Value::parse(item.get("value"), &format!("{at}.value"))?;
        if let Some(member) = reserved(name)
            && value.member() != member
        {
            return Err(invalid(format!(
                "{at}: the reserved attribute {name} takes a {member}."
            )));
        }
        if name == "_source_uri" && !matches!(&value, Value::Text(url) if URL.is_match(url)) {
            return Err(invalid(format!(
                "{at}: _source_uri must be a stringValue URL of the form http://, https://, ftp:// or file://, because it is returned as documentUri."
            )));
        }
        out.push(Attribute {
            name: name.into(),
            value,
        });
    }
    Ok(out)
}

pub fn canonical_text<'a>(fields: &'a Input, key: &str) -> &'a str {
    match fields.get(key) {
        Some(Canonical::String(text)) => text,
        _ => "",
    }
}

/// The attributes as the table and the official shape have them.
pub fn stored(attributes: &[Attribute]) -> Raw {
    Raw::Array(
        attributes
            .iter()
            .map(|attribute| {
                Raw::Object(Fields::from([
                    ("name".into(), Raw::String(attribute.name.clone())),
                    ("value".into(), attribute.value.stored()),
                ]))
            })
            .collect(),
    )
}

/// The attributes of a stored document. None when they do not read.
pub fn read(list: &Raw) -> Option<Vec<Attribute>> {
    let Raw::Array(items) = list else {
        return None;
    };
    items
        .iter()
        .map(|item| {
            let Raw::Object(item) = item else {
                return None;
            };
            let Some(Raw::String(name)) = item.get("name") else {
                return None;
            };
            Some(Attribute {
                name: name.clone(),
                value: Value::read(item.get("value")?)?,
            })
        })
        .collect()
}

/// A valid AttributeFilter.
#[derive(Debug)]
pub enum Filter {
    All(Vec<Filter>),
    Any(Vec<Filter>),
    Not(Box<Filter>),
    Test(Test, String, Value),
}

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Test {
    Equals,
    ContainsAll,
    ContainsAny,
    Greater,
    GreaterOrEqual,
    Less,
    LessOrEqual,
}

impl Filter {
    /// Exactly one operator, with the value types that the official
    /// documentation lists for it.
    pub fn parse(raw: &Canonical, at: &str) -> Result<Self> {
        let Canonical::Object(node) = raw else {
            return Err(internal());
        };
        let mut members = node.iter();
        let (Some((op, value)), None) = (members.next(), members.next()) else {
            return Err(invalid(format!(
                "{at} must set exactly one filter operator."
            )));
        };
        let at = format!("{at}.{op}");
        let all = || {
            let Canonical::Array(nodes) = value else {
                return Err(internal());
            };
            nodes
                .iter()
                .enumerate()
                .map(|(i, node)| Self::parse(node, &format!("{at}[{i}]")))
                .collect::<Result<Vec<_>>>()
        };
        let test = match op.as_str() {
            "andAllFilters" => return all().map(Self::All),
            "orAllFilters" => return all().map(Self::Any),
            "notFilter" => return Ok(Self::Not(Box::new(Self::parse(value, &at)?))),
            "equalsTo" => Test::Equals,
            "containsAll" => Test::ContainsAll,
            "containsAny" => Test::ContainsAny,
            "greaterThan" => Test::Greater,
            "greaterThanOrEquals" => Test::GreaterOrEqual,
            "lessThan" => Test::Less,
            "lessThanOrEquals" => Test::LessOrEqual,
            _ => return Err(internal()),
        };
        let Canonical::Object(attribute) = value else {
            return Err(internal());
        };
        let value = Value::parse(attribute.get("value"), &format!("{at}.value"))?;
        let (fits, types) = match test {
            Test::Equals => (true, ""),
            Test::ContainsAll | Test::ContainsAny => {
                (matches!(value, Value::List(_)), "stringListValue")
            }
            _ => (
                matches!(value, Value::Long(_) | Value::Date(_)),
                "longValue and dateValue",
            ),
        };
        if !fits {
            return Err(invalid(format!("{at} supports only {types}.")));
        }
        let name = canonical_text(attribute, "name").into();
        Ok(Self::Test(test, name, value))
    }

    /// Values of different types never match, nor does a missing attribute.
    pub fn matches(&self, attributes: &[Attribute]) -> bool {
        match self {
            Self::All(nodes) => nodes.iter().all(|node| node.matches(attributes)),
            Self::Any(nodes) => nodes.iter().any(|node| node.matches(attributes)),
            Self::Not(node) => !node.matches(attributes),
            Self::Test(test, name, want) => attributes
                .iter()
                .find(|attribute| attribute.name == *name)
                .is_some_and(|attribute| compare(*test, &attribute.value, want)),
        }
    }
}

fn compare(test: Test, have: &Value, want: &Value) -> bool {
    if test == Test::Equals {
        return have == want;
    }
    let order = match (have, want) {
        (Value::List(have), Value::List(want)) => {
            return match test {
                Test::ContainsAll => want.iter().all(|item| have.contains(item)),
                Test::ContainsAny => want.iter().any(|item| have.contains(item)),
                _ => false,
            };
        }
        (Value::Long(have), Value::Long(want)) => have.cmp(want),
        (Value::Date(have), Value::Date(want)) => have.cmp(want),
        _ => return false,
    };
    match test {
        Test::Greater => order.is_gt(),
        Test::GreaterOrEqual => order.is_ge(),
        Test::Less => order.is_lt(),
        Test::LessOrEqual => order.is_le(),
        _ => false,
    }
}
