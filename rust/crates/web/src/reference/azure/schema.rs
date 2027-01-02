use serde_json::{Value, json};

pub(super) struct Schemas<'a> {
    definitions: &'a Value,
    pub(super) output: Value,
}

impl<'a> Schemas<'a> {
    pub(super) fn new(definitions: &'a Value) -> Self {
        Self {
            definitions,
            output: json!({}),
        }
    }
    pub(super) fn content(&mut self, name: &str) -> Value {
        json!({"application/json":{"schema":self.reference(name)}})
    }

    fn reference(&mut self, name: &str) -> Value {
        if self.output.get(name).is_none() {
            // Reserve before walking children: a subtype may inherit from
            // the definition whose discriminator first brought it in.
            self.output[name] = json!({});
            self.output[name] = self.property(&self.definitions[name]);
        }
        json!({"$ref":format!("#/components/schemas/{name}")})
    }

    fn property(&mut self, s: &Value) -> Value {
        if let Some(name) = s["$ref"].as_str() {
            let reference = self.reference(name);
            return if s["readOnly"] == true {
                json!({"allOf":[reference],"readOnly":true})
            } else {
                reference
            };
        }
        let mut out = json!({});
        for key in [
            "type",
            "format",
            "pattern",
            "enum",
            "required",
            "minLength",
            "maxLength",
            "minItems",
            "maxItems",
            "minimum",
            "maximum",
        ] {
            let v = &s[key];
            if !v.is_null() && v != "" && !v.as_array().is_some_and(Vec::is_empty) {
                out[key] = v.clone();
            }
        }
        if s["readOnly"] == true {
            out["readOnly"] = Value::Bool(true);
        }
        if let Some(modes) = s["x-ms-mutability"].as_array()
            && !modes.is_empty()
            && !modes.iter().any(|v| v == "read")
        {
            out["writeOnly"] = Value::Bool(true);
        }
        if let Some(items) = s.get("items") {
            out["items"] = self.property(items);
        }
        match &s["additionalProperties"] {
            Value::Bool(true) => out["additionalProperties"] = Value::Bool(true),
            p @ Value::Object(_) => out["additionalProperties"] = self.property(p),
            _ => {}
        }
        if let Some(props) = s["properties"].as_object() {
            for (name, child) in props {
                out["properties"][name] = self.property(child);
            }
        }
        if let Some(parts) = s["allOf"].as_array().filter(|a| !a.is_empty()) {
            out["allOf"] = Value::Array(parts.iter().map(|p| self.property(p)).collect());
        }
        if let Some(name) = s["discriminator"].as_str().filter(|s| !s.is_empty()) {
            let mut mapping = json!({});
            if let Some(subtypes) = s["x-subtypes"].as_object() {
                for (tag, subtype) in subtypes {
                    let reference = self.reference(subtype.as_str().unwrap());
                    mapping[tag] = reference["$ref"].clone();
                }
            }
            out["discriminator"] = json!({"propertyName":name,"mapping":mapping});
        }
        out
    }
}
