//! Bounded EC2 Query trees. The official EC2 model supplies both field
//! names (Groups, TagSpecification, SecurityGroupRuleId) and scalar types.
//! Form errors precede scalar validation, as in catalog.queryInput.
use super::{BTreeMap, Fields, Result, Value, clip, err, invalid};
use std::sync::OnceLock;
const MODEL: &str = include_str!(concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/../../../internal/aws/catalog/models/ec2.json"
));
const MAX_NODES: usize = 4096;
static EC2: OnceLock<Value> = OnceLock::new();

#[derive(Default)]
struct Field<'a> {
    value: Option<&'a str>,
    used: bool,
    children: BTreeMap<&'a str, Field<'a>>,
}
impl<'a> Field<'a> {
    fn tree(fields: &'a Fields) -> Result<Self> {
        let mut root = Self::default();
        let mut total = 0;
        for (key, values) in fields {
            if matches!(key.as_slice(), b"Action" | b"Version") {
                continue;
            }
            let [value] = values.as_slice() else {
                return Err(invalid(format!(
                    "Parameter {} must appear once.",
                    clip(&String::from_utf8_lossy(key))
                )));
            };
            if key.iter().filter(|&&c| c == b'.').count() >= 50 {
                return Err(invalid(format!(
                    "Parameter {} exceeds the simulator's bounded nesting.",
                    clip(&String::from_utf8_lossy(key))
                )));
            }
            let (Ok(key), Ok(value)) = (std::str::from_utf8(key), std::str::from_utf8(value))
            else {
                let mut name = String::new();
                let mut bad = false;
                for chunk in key.utf8_chunks() {
                    if !chunk.valid().is_empty() {
                        name.push_str(chunk.valid());
                        bad = false;
                    }
                    if !chunk.invalid().is_empty() && !bad {
                        name.push('?');
                        bad = true;
                    }
                }
                return Err(invalid(format!(
                    "Parameter {} contains characters XML 1.0 cannot carry.",
                    clip(&name)
                )));
            };
            if !crate::ec2::tags::xml(key) || !crate::ec2::tags::xml(value) {
                return Err(invalid(format!(
                    "Parameter {} contains characters XML 1.0 cannot carry.",
                    clip(key)
                )));
            }
            let mut f = &mut root;
            for segment in key.split('.') {
                if segment.is_empty() {
                    return Err(invalid(format!(
                        "Malformed parameter name {:?}.",
                        clip(key)
                    )));
                }
                f = f.children.entry(segment).or_insert_with(|| {
                    total += 1;
                    Self::default()
                });
                if total > MAX_NODES {
                    return Err(invalid(
                        "The request has more parameters than the simulator's bounded size.",
                    ));
                }
            }
            f.value = Some(value);
        }
        Ok(root)
    }
    fn unused(&self, path: &str) -> Option<String> {
        if self.value.is_some() && !self.used {
            return Some(clip(path));
        }
        self.children
            .iter()
            .find_map(|(key, child)| child.unused(&join(path, key)))
    }
    fn list(&mut self, shapes: &Value, item: &str, path: &str) -> Result<Value> {
        if self.value == Some("") && self.children.is_empty() {
            self.used = true;
            return Ok(Value::Array(vec![]));
        }
        if self.value.is_some() {
            return Err(invalid(format!(
                "Parameter {} must not carry a value.",
                clip(path)
            )));
        }
        let n = self.children.len();
        let mut items = vec![Value::Null; n];
        for key in self.children.keys() {
            if !key
                .parse::<usize>()
                .is_ok_and(|i| i > 0 && i <= n && i.to_string() == *key)
            {
                return Err(invalid(format!(
                    "Parameter {} must be numbered consecutively from 1.",
                    clip(&join(path, key))
                )));
            }
        }
        for (i, out) in items.iter_mut().enumerate() {
            let key = (i + 1).to_string();
            let child = self.children.get_mut(key.as_str()).expect("dense indices");
            let field = join(path, &key);
            *out = child.decode(shapes, item, &field)?.ok_or_else(|| {
                invalid(format!(
                    "Parameter {} does not name a list element.",
                    clip(&field)
                ))
            })?;
        }
        Ok(Value::Array(items))
    }
    fn decode(&mut self, shapes: &Value, kind: &str, path: &str) -> Result<Option<Value>> {
        let shape = &shapes[kind];
        match shape["type"].as_str() {
            Some("structure") => {
                if self.value.is_some() {
                    return Err(invalid(format!(
                        "Parameter {} names a structure and must not carry a value.",
                        clip(path)
                    )));
                }
                let mut out = serde_json::Map::new();
                for (key, member) in shape["members"].as_object().expect("EC2 structure") {
                    let field = wire(key, member);
                    if let Some(child) = self.children.get_mut(field.as_str())
                        && let Some(value) =
                            child.decode(shapes, reference(member), &join(path, &field))?
                    {
                        out.insert(key.clone(), value);
                    }
                }
                Ok(Some(Value::Object(out)))
            }
            Some("list") => self
                .list(shapes, reference(&shape["member"]), path)
                .map(Some),
            _ => {
                self.used = true;
                Ok(self.value.map(Value::from))
            }
        }
    }
}
fn wire(name: &str, member: &Value) -> String {
    if let Some(query) = member["queryName"].as_str() {
        return query.into();
    }
    let mut field = member["locationName"].as_str().unwrap_or(name).to_string();
    if let Some(first) = field.get_mut(..1) {
        first.make_ascii_uppercase();
    }
    field
}
fn reference(v: &Value) -> &str {
    v["shape"].as_str().expect("EC2 member shape")
}
fn join(prefix: &str, key: &str) -> String {
    if prefix.is_empty() {
        key.into()
    } else {
        format!("{prefix}.{key}")
    }
}
fn validate(
    shapes: &Value,
    kind: &str,
    raw: &mut Value,
    path: &str,
    nodes: &mut usize,
) -> Result<()> {
    *nodes += 1;
    if *nodes > MAX_NODES {
        return Err(invalid(format!(
            "Request structure exceeds the simulator's bounded nesting or size at {path}."
        )));
    }
    let shape = &shapes[kind];
    match raw {
        Value::Object(fields) => {
            for (k, v) in fields.iter_mut() {
                validate(
                    shapes,
                    reference(&shape["members"][k]),
                    v,
                    &join(path, k),
                    nodes,
                )?;
            }
            for key in shape["required"]
                .as_array()
                .into_iter()
                .flatten()
                .filter_map(Value::as_str)
            {
                if !fields.contains_key(key) {
                    return Err(err(
                        "MissingParameter",
                        format!("Missing required member {path}.{key}."),
                    ));
                }
            }
        }
        Value::Array(items) => {
            for (i, v) in items.iter_mut().enumerate() {
                validate(
                    shapes,
                    reference(&shape["member"]),
                    v,
                    &format!("{path}[{i}]"),
                    nodes,
                )?;
            }
        }
        Value::String(s) => match shape["type"].as_str() {
            Some("integer") => {
                let n = s
                    .parse::<i64>()
                    .map_err(|_| invalid(format!("Expected an integer for {path}.")))?;
                if let Some(min) = shape["min"].as_i64()
                    && n < min
                {
                    return Err(invalid(format!("{path} must be at least {min}.")));
                }
                if let Some(max) = shape["max"].as_i64()
                    && n > max
                {
                    return Err(invalid(format!("{path} must be at most {max}.")));
                }
                *raw = n.into()
            }
            Some("boolean") => {
                *raw = s
                    .parse::<bool>()
                    .map_err(|_| invalid(format!("Expected a boolean for {path}.")))?
                    .into()
            }
            _ => {
                if let Some(allowed) = shape["enum"].as_array()
                    && !allowed.iter().any(|v| v == s.as_str())
                {
                    let names = allowed
                        .iter()
                        .filter_map(Value::as_str)
                        .collect::<Vec<_>>()
                        .join(", ");
                    return Err(invalid(format!("{path} must be one of {names}.")));
                }
            }
        },
        _ => {}
    }
    Ok(())
}

pub(in crate::ec2) fn model() -> &'static Value {
    EC2.get_or_init(|| serde_json::from_str(MODEL).expect("checked-in EC2 service model"))
}

pub(in crate::ec2) fn decode(action: &str, fields: &Fields) -> Result<Value> {
    let model = model();
    let shapes = &model["shapes"];
    let kind = model["operations"][action]["input"]
        .as_str()
        .ok_or_else(|| invalid("Unknown EC2 operation."))?;
    let mut root = Field::tree(fields)?;
    let mut raw = root
        .decode(shapes, kind, "")?
        .expect("EC2 operation structure");
    if let Some(path) = root.unused("") {
        return Err(err(
            "UnsupportedOperation",
            format!("Unknown parameter {path} is not part of the official input shape."),
        ));
    }
    validate(shapes, kind, &mut raw, kind, &mut 0)?;
    Ok(raw)
}
