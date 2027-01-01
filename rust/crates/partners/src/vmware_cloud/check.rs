//! Hold the query and the body of a request against the description of the
//! operation. A null, an empty text and an empty list say that a member is not
//! there: official clients send all of them.
use super::spec::{Field, Kind};
use serde::de::{self, Deserialize, DeserializeSeed, MapAccess, SeqAccess, Visitor};
use serde_json::{Map, Value};
use std::fmt;
use tenka_sim_rules::partners::vmware_cloud::{self as rules, Fault, MAX_HOSTS, invalid};

type Members = Map<String, Value>;

const MAX_BODY: usize = 64 << 10;
const MAX_DEPTH: u8 = 8;

fn shown(name: &str) -> String {
    format!("{:?}", name.chars().take(64).collect::<String>())
}

/// form_urlencoded takes a wrong escape as it is. The API refuses it.
pub fn escaped(text: &str) -> bool {
    text.split('%').skip(1).all(|rest| {
        rest.as_bytes()
            .get(..2)
            .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
    })
}

pub fn query(fields: &[Field], raw: &str) -> Result<Members, Fault> {
    if !escaped(raw) || raw.contains(';') {
        return Err(invalid("The query is not valid."));
    }
    let mut values = Members::new();
    for (name, text) in form_urlencoded::parse(raw.as_bytes()) {
        if values.contains_key(name.as_ref()) {
            return Err(invalid(format!(
                "The query parameter {} is there more than once.",
                shown(&name)
            )));
        }
        let kind = fields.iter().find(|f| f.name == name).map(|f| f.kind);
        let value = match kind {
            Some(Kind::Integer) => text.parse::<i64>().ok().map(Value::from),
            Some(Kind::Boolean) => text.parse::<bool>().ok().map(Value::from),
            _ => None,
        };
        values.insert(
            name.into_owned(),
            value.unwrap_or_else(|| text.into_owned().into()),
        );
    }
    members(fields, values, "The query parameter ")
}

pub fn body(fields: &[Field], data: &[u8]) -> Result<Members, Fault> {
    if data.len() > MAX_BODY {
        return Err(Fault(
            413,
            "INVALID_REQUEST",
            "The request body is larger than 64 KiB.".into(),
        ));
    }
    if fields.is_empty() && data.iter().all(u8::is_ascii_whitespace) {
        return Ok(Members::new());
    }
    match serde_json::from_slice(data) {
        Ok(Strict(Value::Object(object))) => members(fields, object, "The member "),
        _ => Err(invalid(
            "The request body must be one JSON object without repeated members.",
        )),
    }
}

fn members(fields: &[Field], mut values: Members, at: &str) -> Result<Members, Fault> {
    if let Some(name) = values
        .keys()
        .find(|name| fields.iter().all(|f| f.name != *name))
    {
        return Err(invalid(format!("{at}{} is not known.", shown(name))));
    }
    let mut checked = Members::new();
    for field in fields {
        let value = values.remove(field.name).unwrap_or_default();
        if value.is_null() || value == "" || value.as_array().is_some_and(Vec::is_empty) {
            if field.required {
                return Err(invalid(format!("{at}{} is required.", field.name)));
            }
            continue;
        }
        let at = format!("{at}{}", field.name);
        if field.unserved {
            return Err(rules::unsupported(format!(
                "{at} is not served by TenkaCloud Simulator."
            )));
        }
        let value = if !field.list {
            one(field, value, &at)?
        } else if let Value::Array(items) = value
            && items.len() <= MAX_HOSTS
        {
            items
                .into_iter()
                .map(|item| one(field, item, &at))
                .collect::<Result<_, _>>()?
        } else {
            return Err(invalid(format!(
                "{at} must be a list of at most {MAX_HOSTS} values."
            )));
        };
        checked.insert(field.name.into(), value);
    }
    Ok(checked)
}

fn one(field: &Field, value: Value, at: &str) -> Result<Value, Fault> {
    let wrong = |what: &str| Err(invalid(format!("{at} must be {what}.")));
    match field.kind {
        Kind::Text => {
            let Some(text) = value.as_str().filter(|s| rules::text(s)) else {
                return wrong("a text of 1 to 128 characters");
            };
            if !field.options.is_empty() && !field.options.contains(&text) {
                return wrong(&format!("one of {}", field.options.join(", ")));
            }
        }
        Kind::Integer => {
            if !value
                .as_i64()
                .is_some_and(|n| (0..=i64::from(i32::MAX)).contains(&n))
            {
                return wrong("a whole number");
            }
        }
        Kind::Boolean => {
            if !value.is_boolean() {
                return wrong("true or false");
            }
        }
        Kind::Object => {
            let Value::Object(object) = value else {
                return wrong("an object");
            };
            return members(field.fields, object, &format!("{at}.")).map(Value::Object);
        }
    }
    Ok(value)
}

/// One JSON value without repeated members that nests at most eight times.
struct Strict(Value);

impl<'de> Deserialize<'de> for Strict {
    fn deserialize<D: de::Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        Nested(0).deserialize(d).map(Self)
    }
}

#[derive(Clone, Copy)]
struct Nested(u8);

impl Nested {
    fn deeper<E: de::Error>(self) -> Result<Self, E> {
        if self.0 == MAX_DEPTH {
            return Err(E::custom("nested too deeply"));
        }
        Ok(Self(self.0 + 1))
    }
}

impl<'de> DeserializeSeed<'de> for Nested {
    type Value = Value;
    fn deserialize<D: de::Deserializer<'de>>(self, d: D) -> Result<Value, D::Error> {
        d.deserialize_any(self)
    }
}

impl<'de> Visitor<'de> for Nested {
    type Value = Value;
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("a JSON value")
    }
    fn visit_unit<E>(self) -> Result<Value, E> {
        Ok(Value::Null)
    }
    fn visit_bool<E>(self, value: bool) -> Result<Value, E> {
        Ok(value.into())
    }
    fn visit_i64<E>(self, value: i64) -> Result<Value, E> {
        Ok(value.into())
    }
    fn visit_u64<E>(self, value: u64) -> Result<Value, E> {
        Ok(value.into())
    }
    fn visit_f64<E>(self, value: f64) -> Result<Value, E> {
        Ok(value.into())
    }
    fn visit_str<E>(self, value: &str) -> Result<Value, E> {
        Ok(value.into())
    }
    fn visit_seq<A: SeqAccess<'de>>(self, mut items: A) -> Result<Value, A::Error> {
        let inner = self.deeper()?;
        let mut list = Vec::new();
        while let Some(item) = items.next_element_seed(inner)? {
            list.push(item);
        }
        Ok(list.into())
    }
    fn visit_map<A: MapAccess<'de>>(self, mut pairs: A) -> Result<Value, A::Error> {
        let inner = self.deeper()?;
        let mut object = Members::new();
        while let Some(name) = pairs.next_key::<String>()? {
            let value = pairs.next_value_seed(inner)?;
            if object.insert(name, value).is_some() {
                return Err(de::Error::custom("repeated member"));
            }
        }
        Ok(object.into())
    }
}
