//! Bounded condition evaluation and selection before resource provisioning.
//! Both branches are checked, including those omitted from the returned value.
use super::{DEPTH, NODES, Object, Result, STRING_BYTES, Value, parameters, value_intrinsic_shape};
use alloc::{collections::BTreeMap, string::String, vec::Vec};
mod links;
mod predicates;
#[cfg(test)]
mod tests;
pub use links::{dependency, links};
pub use predicates::{check_rules, values};
type Flags = BTreeMap<String, bool>;
type Strings = BTreeMap<String, String>;
const LIMIT: usize = 100;

pub fn valid_name(name: &str) -> bool {
    name.len() <= 255
        && name.as_bytes().first().is_some_and(u8::is_ascii_alphabetic)
        && name.bytes().all(|b| b.is_ascii_alphanumeric())
}
pub fn enabled(record: &Object, conditions: &Flags) -> Result<bool> {
    match record.get("Condition") {
        None => Ok(true),
        Some(Value::String(name)) => conditions
            .get(name)
            .copied()
            .ok_or_else(|| "unknown Condition attribute".into()),
        _ => Err("Condition attribute requires a name".into()),
    }
}

pub fn select(value: &Value, conditions: &Flags) -> Result<Option<Value>> {
    Selector {
        conditions,
        nodes: 0,
    }
    .visit(value, 1, false)
}

struct Selector<'a> {
    conditions: &'a Flags,
    nodes: usize,
}
impl Selector<'_> {
    fn visit(&mut self, value: &Value, depth: usize, arm: bool) -> Result<Option<Value>> {
        self.nodes += 1;
        if depth > DEPTH || self.nodes > NODES {
            return Err("conditional value exceeds local depth/node bound".into());
        }
        match value {
            Value::String(text) if text.len() > STRING_BYTES => {
                return Err("conditional string exceeds local byte bound".into());
            }
            Value::Number(raw) => parameters::finite(raw)?,
            Value::Array(items) => {
                let mut selected = Vec::new();
                for item in items {
                    if let Some(item) = self.visit(item, depth + 1, false)? {
                        selected.push(item)
                    }
                }
                return Ok(Some(Value::Array(selected)));
            }
            Value::Object(fields) => {
                if let Some((key, raw)) = fields
                    .iter()
                    .find(|(k, _)| *k == "Ref" || k.starts_with("Fn::"))
                {
                    if fields.len() != 1 {
                        return Err("intrinsic must have exactly one key".into());
                    }
                    match key.as_str() {
                        "Fn::If" => {
                            let Some([condition, yes, no]) = raw.array() else {
                                return Err("If requires exactly three arguments".into());
                            };
                            let Value::String(name) = condition else {
                                return Err("If requires a condition name".into());
                            };
                            let enabled = *self
                                .conditions
                                .get(name)
                                .ok_or("If names unknown condition")?;
                            let yes = self.visit(yes, depth + 1, true)?;
                            let no = self.visit(no, depth + 1, true)?;
                            return Ok(if enabled { yes } else { no });
                        }
                        "Ref" => {
                            let text = raw.text();
                            if text.is_empty() || text.len() > STRING_BYTES {
                                return Err("invalid Ref".into());
                            }
                            if text == "AWS::NoValue" {
                                if !arm {
                                    return Err("NoValue requires a direct If arm".into());
                                }
                                return Ok(None);
                            }
                        }
                        "Fn::Sub" => {
                            if !matches!(raw,Value::String(s) if s.len()<=STRING_BYTES) {
                                return Err("only bounded scalar Sub supported".into());
                            }
                        }
                        "Fn::Select" | "Fn::GetAZs" | "Fn::Base64" | "Fn::Join" | "Fn::Split" => {
                            value_intrinsic_shape(key, raw)?;
                            let mut result = Object::new();
                            if let Some(v) = self.visit(raw, depth + 1, false)? {
                                result.insert(key.clone(), v);
                            }
                            return Ok(Some(Value::Object(result)));
                        }
                        "Fn::GetAtt" => {
                            let valid = match raw {
                                Value::String(s) => {
                                    s.len() <= STRING_BYTES
                                        && s.split_once('.')
                                            .is_some_and(|(a, b)| !a.is_empty() && !b.is_empty())
                                }
                                Value::Array(v) => {
                                    matches!(v.as_slice(),[Value::String(a),Value::String(b)] if !a.is_empty()&&!b.is_empty()&&a.len()+b.len()<STRING_BYTES)
                                }
                                _ => false,
                            };
                            if !valid {
                                return Err("invalid GetAtt".into());
                            }
                        }
                        _ => return Err("unsupported conditional value intrinsic".into()),
                    }
                } else {
                    let mut result = Object::new();
                    for (key, item) in fields {
                        if let Some(item) = self.visit(item, depth + 1, false)? {
                            result.insert(key.clone(), item);
                        }
                    }
                    return Ok(Some(Value::Object(result)));
                }
            }
            _ => (),
        }
        Ok(Some(value.clone()))
    }
}
