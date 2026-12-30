//! Convert the wire tree to canonical values before authorization and storage.
mod pattern;
mod project;
pub(crate) mod scalar;
pub(crate) mod stamp;
#[cfg(test)]
mod tests;
use crate::{
    model::{Model, Shape},
    query::wire_name,
    raw::{Fault, MAX_DEPTH, MAX_NODES, Raw},
};
use base64::{Engine, engine::general_purpose::STANDARD};
pub use project::project;
use std::collections::BTreeMap;
use time::OffsetDateTime;

#[derive(Debug, Clone, PartialEq)]
pub enum Canonical {
    String(String),
    Bool(bool),
    Integer(i64),
    Float(f64),
    Timestamp(OffsetDateTime),
    Blob(Vec<u8>),
    Document(Raw),
    Object(BTreeMap<String, Canonical>),
    Array(Vec<Canonical>),
}
impl Canonical {
    pub fn stored(&self) -> Result<Raw, Fault> {
        Ok(match self {
            Self::String(s) => Raw::String(s.clone()),
            Self::Bool(b) => Raw::Bool(*b),
            Self::Integer(n) => Raw::Number(n.to_string()),
            Self::Float(f) => project::float(&f.to_string(), "json")
                .ok_or_else(|| Fault::invalid("Invalid number."))?,
            Self::Timestamp(t) => Raw::String(stamp::format(*t)),
            Self::Blob(bytes) => Raw::String(STANDARD.encode(bytes)),
            Self::Document(v) => v.clone(),
            Self::Array(a) => Raw::Array(a.iter().map(Self::stored).collect::<Result<_, _>>()?),
            Self::Object(o) => Raw::Object(
                o.iter()
                    .map(|(k, v)| Ok((k.clone(), v.stored()?)))
                    .collect::<Result<_, Fault>>()?,
            ),
        })
    }
}

#[derive(Debug)]
pub struct Failure {
    pub fields: crate::dispatch::Fields,
    pub fault: Fault,
    pub code: Option<String>,
}
impl From<Fault> for Failure {
    fn from(fault: Fault) -> Self {
        Self {
            fault,
            code: None,
            fields: Default::default(),
        }
    }
}
type ResultValue = Result<Canonical, Failure>;
pub fn decode(
    model: &Model,
    shape: &str,
    raw: &Raw,
    at: &str,
    required_errors: &BTreeMap<String, String>,
) -> ResultValue {
    Decoder {
        model,
        nodes: 0,
        required_errors,
    }
    .value(shape, raw, at, 0)
}
struct Decoder<'a> {
    model: &'a Model,
    nodes: usize,
    required_errors: &'a BTreeMap<String, String>,
}
fn malformed() -> Fault {
    Fault {
        kind: "internal".into(),
        message: "Incomplete official shape.".into(),
    }
}
impl Decoder<'_> {
    fn value(&mut self, name: &str, raw: &Raw, at: &str, depth: usize) -> ResultValue {
        self.nodes += 1;
        if self.nodes > MAX_NODES || depth > MAX_DEPTH || matches!(raw, Raw::Deferred(_)) {
            return Err(Fault::invalid(format!(
                "Request structure exceeds the simulator's bounded nesting or size at {at}."
            ))
            .into());
        }
        let shape = self.model.shapes.get(name).ok_or_else(malformed)?;
        if matches!(raw, Raw::Null) {
            return Err(Fault::invalid(format!("Null is not accepted for {at}.")).into());
        }
        match shape.kind.as_str() {
            "structure" if shape.document => {
                self.document(raw, at, depth)?;
                Ok(Canonical::Document(raw.clone()))
            }
            "structure" => self.structure(shape, raw, at, depth),
            "list" => {
                let Raw::Array(items) = raw else {
                    return Err(Fault::invalid(format!("Expected a list for {at}.")).into());
                };
                scalar::length(shape, items.len(), at)?;
                let n = &shape.member.as_ref().ok_or_else(malformed)?.shape;
                items
                    .iter()
                    .enumerate()
                    .map(|(i, v)| self.value(n, v, &format!("{at}[{i}]"), depth + 1))
                    .collect::<Result<_, _>>()
                    .map(Canonical::Array)
            }
            "map" => {
                let Raw::Object(items) = raw else {
                    return Err(Fault::invalid(format!("Expected a map for {at}.")).into());
                };
                scalar::length(shape, items.len(), at)?;
                let key = &shape.key.as_ref().ok_or_else(malformed)?.shape;
                let val = &shape.value.as_ref().ok_or_else(malformed)?.shape;
                let mut out = BTreeMap::new();
                for (k, v) in items {
                    self.value(
                        key,
                        &Raw::String(k.clone()),
                        &format!("{at} key"),
                        depth + 1,
                    )?;
                    out.insert(
                        k.clone(),
                        self.value(val, v, &format!("{at}.{k}"), depth + 1)?,
                    );
                }
                Ok(Canonical::Object(out))
            }
            _ => Ok(scalar::scalar(shape, raw, at)?),
        }
    }
    fn structure(&mut self, shape: &Shape, raw: &Raw, at: &str, depth: usize) -> ResultValue {
        let Raw::Object(object) = raw else {
            return Err(Fault::invalid(format!("Expected an object for {at}.")).into());
        };
        let mut out = BTreeMap::new();
        for (wire, item) in object {
            let (name, m) = shape
                .members
                .get_key_value(wire)
                .filter(|(k, m)| wire_name(self.model, k, m) == *wire)
                .or_else(|| {
                    shape
                        .members
                        .iter()
                        .find(|(k, m)| wire_name(self.model, k, m) == *wire)
                })
                .ok_or_else(|| {
                    Fault::invalid(format!(
                        "Unknown member {at}.{wire} is not part of the official input shape."
                    ))
                })?;
            out.insert(
                name.clone(),
                self.value(&m.shape, item, &format!("{at}.{name}"), depth + 1)?,
            );
        }
        for name in &shape.required {
            if !out.contains_key(name) {
                return Err(Failure {
                    fields: Default::default(),
                    fault: Fault::invalid(format!("Missing required member {at}.{name}.")),
                    code: if depth == 0 {
                        self.required_errors.get(name).cloned()
                    } else {
                        None
                    },
                });
            }
        }
        if shape.union && out.len() != 1 {
            return Err(
                Fault::invalid(format!("Exactly one member of union {at} must be set.")).into(),
            );
        }
        Ok(Canonical::Object(out))
    }
    fn document(&mut self, raw: &Raw, at: &str, depth: usize) -> Result<(), Fault> {
        self.nodes += 1;
        if self.nodes > MAX_NODES || depth > MAX_DEPTH || matches!(raw, Raw::Deferred(_)) {
            return Err(Fault::invalid(format!(
                "Document {at} exceeds the simulator's bounded nesting or size."
            )));
        }
        match raw {
            Raw::Object(m) => {
                for item in m.values() {
                    self.document(item, at, depth + 1)?
                }
            }
            Raw::Array(a) => {
                for item in a {
                    self.document(item, at, depth + 1)?
                }
            }
            Raw::Number(n) if n.parse::<f64>().is_ok_and(f64::is_infinite) => {
                return Err(Fault::invalid(format!(
                    "Document {at} holds a number outside the range of a double."
                )));
            }
            _ => {}
        }
        Ok(())
    }
}
