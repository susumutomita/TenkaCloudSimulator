//! Resolve one bounded tree at a time against a shared stack-wide byte budget.
use super::{
    DEPTH, NODES, Object, Result, STRING_BYTES, Value, Values,
    intrinsics::{attribute, select_index},
    sub_parts, value_intrinsic_shape,
};
use crate::aws::REGIONS;
use alloc::{format, string::String, vec::Vec};
use base64::{Engine, engine::general_purpose::STANDARD};

fn append(out: &mut String, text: &str, error: &str) -> Result<()> {
    if text.len() > STRING_BYTES - out.len() {
        return Err(error.into());
    }
    out.push_str(text);
    Ok(())
}

fn join(separator: &str, list: Value) -> Result<Value> {
    let Value::Array(items) = list else {
        return Err("Join requires a list".into());
    };
    let mut out = String::new();
    let error = "Join result exceeds local byte bound";
    for (i, item) in items.into_iter().enumerate() {
        let Value::String(text) = item else {
            return Err("Join requires a list of strings".into());
        };
        if i != 0 {
            append(&mut out, separator, error)?;
        }
        append(&mut out, &text, error)?;
    }
    Ok(Value::String(out))
}

impl Values {
    pub fn resolve(&mut self, value: &Value) -> Result<Value> {
        let mut nodes = 0;
        self.node(value, 1, &mut nodes)
    }

    fn node(&mut self, value: &Value, depth: usize, nodes: &mut usize) -> Result<Value> {
        *nodes += 1;
        if depth > DEPTH || *nodes > NODES {
            return Err("resolved value exceeds local depth/node bound".into());
        }
        let resolved = match value {
            Value::String(_) | Value::Bool(_) | Value::Null => value.clone(),
            Value::Number(_) => return Err("unsupported template value".into()),
            Value::Object(obj) => self.mapping(obj, depth + 1, nodes)?,
            Value::Array(items) => {
                let mut out = Vec::new();
                for item in items {
                    out.push(self.node(item, depth + 1, nodes)?);
                }
                Value::Array(out)
            }
        };
        if let Value::String(text) = &resolved {
            if text.len() > STRING_BYTES {
                return Err("resolved string exceeds local byte bound".into());
            }
            self.budget.text(text)?;
        } else {
            self.budget.take("false,".len())?;
        }
        Ok(resolved)
    }

    fn mapping(&mut self, obj: &Object, depth: usize, nodes: &mut usize) -> Result<Value> {
        if let Some(raw) = obj.get("Ref") {
            let key = raw.text();
            return self
                .refs
                .get(key)
                .filter(|_| obj.len() == 1)
                .cloned()
                .map(Value::String)
                .ok_or_else(|| format!("unknown Ref {key}"));
        }
        if let Some(raw) = obj.get("Fn::GetAtt") {
            let key = attribute(raw);
            return self
                .attrs
                .get(&key)
                .filter(|_| obj.len() == 1)
                .cloned()
                .map(Value::String)
                .ok_or_else(|| format!("unknown GetAtt {key}"));
        }
        if let Some(raw) = obj.get("Fn::Sub") {
            if obj.len() != 1 || !matches!(raw, Value::String(_)) {
                return Err("only scalar Fn::Sub is supported".into());
            }
            return self.sub(raw.text()).map(Value::String);
        }
        for key in [
            "Fn::Select",
            "Fn::GetAZs",
            "Fn::Base64",
            "Fn::Join",
            "Fn::Split",
        ] {
            let Some(raw) = obj.get(key) else {
                continue;
            };
            if obj.len() != 1 {
                return Err("intrinsic must have exactly one key".into());
            }
            value_intrinsic_shape(key, raw)?;
            return self.intrinsic(key, raw, depth, nodes);
        }
        let mut out = Object::new();
        for (key, child) in obj {
            if key.starts_with("Fn::") {
                return Err(format!("unsupported intrinsic {key}"));
            }
            let value = self.node(child, depth, nodes)?;
            self.budget.text(key)?;
            out.insert(key.clone(), value);
        }
        Ok(Value::Object(out))
    }

    fn intrinsic(
        &mut self,
        key: &str,
        raw: &Value,
        depth: usize,
        nodes: &mut usize,
    ) -> Result<Value> {
        match key {
            "Fn::Base64" => {
                let Value::String(text) = self.node(raw, depth, nodes)? else {
                    return Err("Base64 input must resolve to a string".into());
                };
                if text.len().div_ceil(3) * 4 > STRING_BYTES {
                    return Err("Base64 result exceeds local byte bound".into());
                }
                Ok(Value::String(STANDARD.encode(text.as_bytes())))
            }
            "Fn::GetAZs" => {
                let Value::String(mut region) = self.node(raw, depth, nodes)? else {
                    return Err("GetAZs region must resolve to a string".into());
                };
                if region.is_empty() {
                    region = self.refs.get("AWS::Region").cloned().unwrap_or_default();
                }
                if !REGIONS.contains(&region.as_str()) {
                    return Err("GetAZs requires a supported local region".into());
                }
                self.strings(
                    ['a', 'b', 'c']
                        .into_iter()
                        .map(|suffix| format!("{region}{suffix}")),
                )
            }
            _ => {
                let Some([first, second]) = raw.array() else {
                    return Err("intrinsic must have exactly two arguments".into());
                };
                if key == "Fn::Select" {
                    // The literal index is the only permitted numeric carrier.
                    let index = if first.object().is_some() {
                        select_index(&self.node(first, depth, nodes)?)?
                    } else {
                        select_index(first)?
                    };
                    let Value::Array(mut list) = self.node(second, depth, nodes)? else {
                        return Err("Select requires a list with an in-range index".into());
                    };
                    if index >= list.len() {
                        return Err("Select requires a list with an in-range index".into());
                    }
                    if list.contains(&Value::Null) {
                        return Err("Select list cannot contain null".into());
                    }
                    return Ok(list.swap_remove(index));
                }
                let value = self.node(second, depth, nodes)?;
                let sep = first.text();
                if key == "Fn::Join" {
                    return join(sep, value);
                }
                let Value::String(text) = value else {
                    return Err("Split requires a string".into());
                };
                if text.matches(sep).count() >= NODES {
                    return Err("Split result exceeds local list bound".into());
                }
                self.strings(text.split(sep).map(String::from))
            }
        }
    }

    fn strings(&mut self, items: impl Iterator<Item = String>) -> Result<Value> {
        let mut values = Vec::new();
        for text in items {
            self.budget.text(&text)?;
            values.push(Value::String(text));
        }
        Ok(Value::Array(values))
    }

    fn sub(&self, source: &str) -> Result<String> {
        let mut out = String::new();
        for part in sub_parts(source)? {
            let literal;
            let value = if part.escaped {
                literal = format!("${{{}}}", part.name);
                &literal
            } else if part.name.is_empty() {
                part.text
            } else {
                self.refs
                    .get(part.name)
                    .or_else(|| self.attrs.get(part.name))
                    .ok_or_else(|| format!("unknown substitution {}", part.name))?
            };
            append(&mut out, value, "Sub result exceeds local byte bound")?;
        }
        Ok(out)
    }
}
