//! JSON bodies that hold what the simulator reads and nothing else. A body is
//! refused for the first fault in the order of its text.
use super::{Fault, Refusal, Result, invalid};
use serde::{
    Deserializer,
    de::{DeserializeOwned, DeserializeSeed, Error, MapAccess, SeqAccess, Visitor},
};
use serde_json::{Map, Value};
use std::{cell::RefCell, collections::BTreeSet, fmt};

/// What a body may hold.
#[derive(Default)]
pub struct Rules<'a> {
    pub members: &'a [&'a str],
    /// Down to which depth null is a value.
    pub nulls: usize,
    /// Members that change nothing, whatever their value is.
    pub ignored: &'a [&'a str],
    /// Members that change nothing if they are null or have the given value.
    pub unset: &'a [(&'a str, Option<&'a str>)],
}

/// The members that the rules name.
pub fn read(data: &[u8], rules: &Rules) -> Result<Map<String, Value>> {
    // Whether the last text ends is for the parser to say.
    let paired = |data: &[u8]| tenka_sim_wire::local::valid_unicode_escapes(data);
    if std::str::from_utf8(data).is_err() || !paired(data) && !paired(&[data, b"\""].concat()) {
        return Err(invalid("JSON must preserve valid UTF-8 scalar values.").into());
    }
    let refused = RefCell::new(None);
    let mut json = serde_json::Deserializer::from_slice(data);
    let top = Walk {
        rules,
        depth: 0,
        refused: &refused,
    };
    let Ok(value) = top.deserialize(&mut json) else {
        let broken = || invalid("Expected one strict JSON object without duplicate/null fields.");
        return Err(refused.take().unwrap_or_else(broken).into());
    };
    if json.end().is_err() {
        return Err(invalid("Expected exactly one JSON object.").into());
    }
    match value {
        Value::Object(members) => Ok(members),
        _ => Err(unfit()),
    }
}

/// The members as the fields of a type. Null is no value.
pub fn typed<T: DeserializeOwned>(mut members: Map<String, Value>) -> Result<T> {
    members.retain(|_, value| !value.is_null());
    T::deserialize(Value::Object(members)).map_err(|_| unfit())
}

fn unfit() -> Fault {
    invalid("Invalid or unsupported JSON field.").into()
}

#[derive(Clone, Copy)]
struct Walk<'a> {
    rules: &'a Rules<'a>,
    depth: usize,
    refused: &'a RefCell<Option<Refusal>>,
}

fn refuse<T, E: Error>(
    at: &RefCell<Option<Refusal>>,
    refusal: Refusal,
) -> std::result::Result<T, E> {
    at.replace(Some(refusal));
    Err(E::custom("refused"))
}

impl<'de> DeserializeSeed<'de> for Walk<'_> {
    type Value = Value;
    fn deserialize<D: Deserializer<'de>>(self, input: D) -> std::result::Result<Value, D::Error> {
        if self.depth > 16 {
            let refusal = invalid("JSON nesting exceeds the local limit.");
            return refuse(self.refused, refusal);
        }
        input.deserialize_any(self)
    }
}

impl<'de> Visitor<'de> for Walk<'_> {
    type Value = Value;
    fn expecting(&self, f: &mut fmt::Formatter) -> fmt::Result {
        f.write_str("JSON")
    }
    fn visit_unit<E: Error>(self) -> std::result::Result<Value, E> {
        if (1..=self.rules.nulls).contains(&self.depth) {
            return Ok(Value::Null);
        }
        refuse(self.refused, invalid("Null JSON fields are not supported."))
    }
    fn visit_bool<E>(self, v: bool) -> std::result::Result<Value, E> {
        Ok(v.into())
    }
    fn visit_i64<E>(self, v: i64) -> std::result::Result<Value, E> {
        Ok(v.into())
    }
    fn visit_u64<E>(self, v: u64) -> std::result::Result<Value, E> {
        Ok(v.into())
    }
    fn visit_f64<E>(self, v: f64) -> std::result::Result<Value, E> {
        Ok(v.into())
    }
    fn visit_str<E>(self, v: &str) -> std::result::Result<Value, E> {
        Ok(v.into())
    }
    fn visit_seq<A: SeqAccess<'de>>(self, mut seq: A) -> std::result::Result<Value, A::Error> {
        let inner = Self {
            depth: self.depth + 1,
            ..self
        };
        let mut out = vec![];
        while let Some(value) = seq.next_element_seed(inner)? {
            out.push(value);
        }
        Ok(out.into())
    }
    fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> std::result::Result<Value, A::Error> {
        let inner = Self {
            depth: self.depth + 1,
            ..self
        };
        let mut out = Map::new();
        let mut seen = BTreeSet::new();
        while let Some(name) = map.next_key::<String>()? {
            if !seen.insert(name.clone()) {
                return refuse(self.refused, invalid("Duplicate JSON field."));
            }
            if self.depth > 0 || self.rules.members.contains(&name.as_str()) {
                out.insert(name, map.next_value_seed(inner)?);
            } else if self.rules.ignored.contains(&name.as_str()) {
                map.next_value_seed(inner)?;
            } else {
                map.next_value_seed(Unknown {
                    name: &name,
                    unset: self.rules.unset.iter().find(|(n, _)| *n == name),
                    refused: self.refused,
                })?;
            }
        }
        Ok(out.into())
    }
}

/// The value of a member that the simulator does not support.
struct Unknown<'a> {
    name: &'a str,
    unset: Option<&'a (&'a str, Option<&'a str>)>,
    refused: &'a RefCell<Option<Refusal>>,
}

impl Unknown<'_> {
    fn check<E: Error>(self, unset: bool) -> std::result::Result<(), E> {
        if unset {
            return Ok(());
        }
        let name = crate::message::quoted(self.name, 64);
        let refusal = invalid(format!("The simulator does not support the field {name}."));
        refuse(self.refused, refusal)
    }
}

impl<'de> DeserializeSeed<'de> for Unknown<'_> {
    type Value = ();
    fn deserialize<D: Deserializer<'de>>(self, input: D) -> std::result::Result<(), D::Error> {
        input.deserialize_any(self)
    }
}

impl<'de> Visitor<'de> for Unknown<'_> {
    type Value = ();
    fn expecting(&self, f: &mut fmt::Formatter) -> fmt::Result {
        f.write_str("a value")
    }
    fn visit_unit<E: Error>(self) -> std::result::Result<(), E> {
        let known = self.unset.is_some();
        self.check(known)
    }
    fn visit_str<E: Error>(self, v: &str) -> std::result::Result<(), E> {
        let same = self.unset.is_some_and(|(_, value)| *value == Some(v));
        self.check(same)
    }
    fn visit_bool<E: Error>(self, _: bool) -> std::result::Result<(), E> {
        self.check(false)
    }
    fn visit_i64<E: Error>(self, _: i64) -> std::result::Result<(), E> {
        self.check(false)
    }
    fn visit_u64<E: Error>(self, _: u64) -> std::result::Result<(), E> {
        self.check(false)
    }
    fn visit_f64<E: Error>(self, _: f64) -> std::result::Result<(), E> {
        self.check(false)
    }
    fn visit_seq<A: SeqAccess<'de>>(self, _: A) -> std::result::Result<(), A::Error> {
        self.check(false)
    }
    fn visit_map<A: MapAccess<'de>>(self, _: A) -> std::result::Result<(), A::Error> {
        self.check(false)
    }
}
