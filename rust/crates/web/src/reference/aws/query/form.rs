//! Query request parameters are dotted field names. Once a list or map
//! introduces an index, descendants become regular-expression properties.
use super::{Catalog, Value, json, text};

fn quote(key: &str) -> String {
    let mut out = String::new();
    for c in key.chars() {
        if r"\.+*?()|[]{}^$".contains(c) {
            out.push('\\');
        }
        out.push(c);
    }
    out
}

#[derive(Default)]
struct Path {
    literal: String,
    pattern: String,
}

impl Path {
    fn child(&self, name: &str) -> Self {
        if self.pattern.is_empty() {
            return Self {
                literal: name.to_owned(),
                pattern: quote(name),
            };
        }
        let literal = if self.literal.is_empty() {
            String::new()
        } else {
            format!("{}.{name}", self.literal)
        };
        Self {
            literal,
            pattern: format!(r"{}\.{}", self.pattern, quote(name)),
        }
    }
    fn indexed(&self, element: &str) -> Self {
        let mut pattern = self.pattern.clone();
        if !element.is_empty() {
            pattern.push_str(r"\.");
            pattern.push_str(&quote(element));
        }
        pattern.push_str(r"\.[1-9][0-9]*");
        Self {
            literal: String::new(),
            pattern,
        }
    }
}

struct Form<'a> {
    catalog: &'a mut Catalog,
    ec2: bool,
    props: Value,
    patterns: Value,
}

impl Catalog {
    pub(super) fn form(&mut self, action: &str, input: &str, ec2: bool) -> (Value, Value) {
        let version = &self.model["metadata"]["apiVersion"];
        let mut example = json!({"Action":action,"Version":version});
        let props = json!({"Action":{"type":"string","const":action},"Version":{"type":"string","const":version}});
        let mut required = vec!["Action".to_owned(), "Version".to_owned()];
        let mut nested = Vec::new();
        let shape = self.model["shapes"][input].clone();
        let mut form = Form {
            catalog: self,
            ec2,
            props,
            patterns: json!({}),
        };
        for (name, member) in shape["members"].as_object().into_iter().flatten() {
            let key = form.member(name, member, &Path::default(), 0);
            if !shape["required"]
                .as_array()
                .is_some_and(|list| list.iter().any(|r| r == name))
            {
                continue;
            }
            let target = &form.catalog.model["shapes"][text(&member["shape"])];
            if let Some(first) = target["enum"].as_array().and_then(|v| v.first()) {
                example[&key] = first.clone();
            } else {
                match text(&target["type"]) {
                    "string" => example[&key] = json!("example"),
                    "integer" | "long" => example[&key] = json!("1"),
                    "boolean" => example[&key] = json!("false"),
                    _ => {}
                }
            }
            if form.props.get(&key).is_some() && target["type"] != "list" {
                required.push(key);
            } else {
                nested.push(key);
            }
        }
        let mut schema = json!({"type":"object","title":action,"properties":form.props,"required":required,"additionalProperties":false});
        if !form.patterns.as_object().unwrap().is_empty() {
            schema["patternProperties"] = form.patterns;
        }
        if !nested.is_empty() {
            schema["description"] = json!(format!(
                "Required list or structure members: {}.",
                nested.join(", ")
            ));
        }
        (schema, example)
    }
}

impl Form<'_> {
    fn insert(&mut self, path: &Path, value: Value) {
        if path.literal.is_empty() {
            self.patterns[format!("^{}$", path.pattern)] = value;
        } else {
            self.props[&path.literal] = value;
        }
    }

    // EC2 changes only request names. Normalize on traversal, preserving the
    // original shapes used by XML responses even when an input shares them.
    fn member(&mut self, name: &str, member: &Value, parent: &Path, depth: usize) -> String {
        let target = &self.catalog.model["shapes"][text(&member["shape"])];
        let own = if self.ec2 {
            if let Some(key) = member["queryName"].as_str().filter(|s| !s.is_empty()) {
                key.to_owned()
            } else {
                let mut key = self.catalog.serial_name(member, "").to_owned();
                if let Some(first) = key.get_mut(..1) {
                    first.make_ascii_uppercase();
                }
                if key.is_empty() { name.to_owned() } else { key }
            }
        } else {
            self.catalog.serial_name(member, name).to_owned()
        };
        let key = if !self.ec2
            && target["type"] == "list"
            && (member["flattened"] == true || target["flattened"] == true)
        {
            self.catalog.serial_name(&target["member"], &own).to_owned()
        } else {
            own.clone()
        };
        let path = parent.child(&key);
        // A flattened list can serialize an empty list under its member's
        // own name, while numbered entries use the renamed element.
        if key != own {
            self.insert(&parent.child(&own), empty_list());
        }
        self.fields(member, &path, depth, key != own);
        key
    }

    fn fields(&mut self, member: &Value, path: &Path, depth: usize, renamed: bool) {
        if depth > 8 {
            return;
        }
        let name = text(&member["shape"]);
        let shape = self.catalog.model["shapes"][name].clone();
        let flat = (self.ec2 && shape["type"] == "list")
            || member["flattened"] == true
            || shape["flattened"] == true;
        match text(&shape["type"]) {
            "structure" => {
                for (key, child) in shape["members"].as_object().into_iter().flatten() {
                    self.member(key, child, path, depth + 1);
                }
            }
            "list" => {
                if !renamed {
                    self.insert(path, empty_list());
                }
                let child = &shape["member"];
                let element = if flat {
                    ""
                } else {
                    self.catalog.serial_name(child, "member")
                };
                self.fields(child, &path.indexed(element), depth + 1, false);
            }
            "map" => {
                let pair = path.indexed(if flat { "" } else { "entry" });
                let key = pair.child(self.catalog.serial_name(&shape["key"], "key"));
                let value = pair.child(self.catalog.serial_name(&shape["value"], "value"));
                let schema = self.catalog.schema(text(&shape["key"]["shape"]));
                self.insert(&key, schema);
                self.fields(&shape["value"], &value, depth + 1, false);
            }
            _ => {
                let schema = self.catalog.schema(name);
                self.insert(path, schema);
            }
        }
    }
}

fn empty_list() -> Value {
    json!({"type":"string","const":"","description":"An empty list."})
}
