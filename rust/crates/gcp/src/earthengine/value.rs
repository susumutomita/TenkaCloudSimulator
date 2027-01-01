//! Values of an expression: JSON, and what only algorithms make.
use super::{
    algorithms::Region,
    image::{Band, Reducer},
};
use crate::front::{Result, wrong};
use serde::de::{DeserializeSeed, Deserializer, Error, MapAccess, SeqAccess, Visitor};
use serde_json::{Map, Value as Json};
use std::{collections::BTreeMap, fmt, rc::Rc};

/// The levels of a graph. Its JSON may have twice as many.
pub const MOST_LEVELS: usize = 200;
/// The bytes of a value in a reply.
const MOST_RESULT: i64 = 1 << 20;

/// Values share their parts, so a copy is cheap.
#[derive(Clone)]
pub enum Value {
    Null,
    Flag(bool),
    Number(f64),
    Text(Rc<str>),
    List(Rc<Vec<Value>>),
    Map(Rc<BTreeMap<String, Value>>),
    Image(Rc<Vec<Band>>),
    Region(Rc<Region>),
    /// A reference system without a transform of its own.
    Projection(Rc<str>),
    Reducer(Reducer),
}

/// Reads one JSON value. None when it repeats a key, is nested too deeply or
/// holds a number beyond a double.
pub fn parse(raw: &str) -> Option<Value> {
    let mut deserializer = serde_json::Deserializer::from_str(raw);
    deserializer.disable_recursion_limit();
    let value = Level(0).deserialize(&mut deserializer).ok()?;
    deserializer.end().ok()?;
    Some(value)
}

struct Level(usize);

impl<'de> DeserializeSeed<'de> for Level {
    type Value = Value;
    fn deserialize<D: Deserializer<'de>>(self, d: D) -> std::result::Result<Value, D::Error> {
        if self.0 > 2 * MOST_LEVELS {
            return Err(D::Error::custom("too deep"));
        }
        d.deserialize_any(self)
    }
}

impl<'de> Visitor<'de> for Level {
    type Value = Value;
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("a JSON value")
    }
    fn visit_unit<E>(self) -> std::result::Result<Value, E> {
        Ok(Value::Null)
    }
    fn visit_bool<E>(self, value: bool) -> std::result::Result<Value, E> {
        Ok(Value::Flag(value))
    }
    fn visit_i64<E>(self, value: i64) -> std::result::Result<Value, E> {
        Ok(Value::Number(value as f64))
    }
    fn visit_u64<E>(self, value: u64) -> std::result::Result<Value, E> {
        Ok(Value::Number(value as f64))
    }
    fn visit_f64<E>(self, value: f64) -> std::result::Result<Value, E> {
        Ok(Value::Number(value))
    }
    fn visit_str<E>(self, value: &str) -> std::result::Result<Value, E> {
        Ok(Value::Text(value.into()))
    }
    fn visit_seq<A: SeqAccess<'de>>(self, mut seq: A) -> std::result::Result<Value, A::Error> {
        let mut out = vec![];
        while let Some(value) = seq.next_element_seed(Level(self.0 + 1))? {
            out.push(value);
        }
        Ok(Value::List(Rc::new(out)))
    }
    fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> std::result::Result<Value, A::Error> {
        let mut out = BTreeMap::new();
        while let Some(key) = map.next_key::<String>()? {
            let value = map.next_value_seed(Level(self.0 + 1))?;
            if out.insert(key, value).is_some() {
                return Err(A::Error::custom("a repeated key"));
            }
        }
        Ok(Value::Map(Rc::new(out)))
    }
}

impl Value {
    /// The value as the JSON of a reply. Values share parts, so the reply can
    /// be far larger than the graph.
    pub fn reply(&self) -> Result<Json> {
        self.json(&mut MOST_RESULT.clone())
    }

    fn json(&self, left: &mut i64) -> Result<Json> {
        *left -= 8;
        // An escaped byte takes up to six.
        let text = |text: &str| 6 * text.len() as i64;
        let out = match self {
            Self::Null => Json::Null,
            Self::Flag(flag) => (*flag).into(),
            Self::Number(number) => {
                *left -= 24;
                (*number).into()
            }
            Self::Text(value) => {
                *left -= text(value);
                value.as_ref().into()
            }
            Self::List(list) => list
                .iter()
                .map(|value| value.json(left))
                .collect::<Result<_>>()?,
            Self::Map(map) => {
                let mut out = Map::new();
                for (key, value) in map.iter() {
                    *left -= text(key);
                    out.insert(key.clone(), value.json(left)?);
                }
                out.into()
            }
            _ => {
                return Err(wrong(
                    "The result of value:compute must be a number, text, list or dictionary. Use image:computePixels for an image.",
                ));
            }
        };
        if *left < 0 {
            return Err(wrong(format!(
                "Computed value too large. The simulator returns at most {MOST_RESULT} bytes."
            )));
        }
        Ok(out)
    }

    pub fn number(&self) -> Option<f64> {
        match self {
            Self::Number(number) => Some(*number),
            _ => None,
        }
    }

    pub fn text(&self) -> Option<&str> {
        match self {
            Self::Text(text) => Some(text),
            _ => None,
        }
    }

    pub fn list(&self) -> Option<&[Value]> {
        match self {
            Self::List(list) => Some(list),
            _ => None,
        }
    }

    pub fn map(&self) -> Option<&BTreeMap<String, Value>> {
        match self {
            Self::Map(map) => Some(map),
            _ => None,
        }
    }
}
