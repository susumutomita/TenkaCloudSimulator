use super::{Catalog, Value, json, text};

pub(super) fn wire<'a>(name: &'a str, member: &'a Value) -> &'a str {
    if text(&member["location"]).is_empty() && !text(&member["locationName"]).is_empty() {
        text(&member["locationName"])
    } else {
        name
    }
}

fn bounded(mut out: Value, shape: &Value, min: &str, max: &str) -> Value {
    for (key, target) in [("min", min), ("max", max)] {
        if !shape[key].is_null() {
            // SDK model bounds are decoded as float64 by Go.
            out[target] = serde_json::from_str(&shape[key].as_f64().unwrap().to_string()).unwrap()
        }
    }
    out
}

impl Catalog {
    pub(super) fn serial_name<'a>(&'a self, r: &'a Value, fallback: &'a str) -> &'a str {
        let target = &self.model["shapes"][text(&r["shape"])];
        [
            text(&r["locationName"]),
            text(&target["locationName"]),
            fallback,
        ]
        .into_iter()
        .find(|n| !n.is_empty())
        .unwrap_or("")
    }

    pub(super) fn schema(&mut self, name: &str) -> Value {
        let query = self.model["metadata"]["protocol"] == "query";
        let shape = self.model["shapes"][name].clone();
        match text(&shape["type"]) {
            "structure" => {
                let reference = json!({"$ref":format!("#/components/schemas/{name}")});
                if !self.schemas[name].is_null() {
                    return reference;
                }
                if shape["document"] == true {
                    self.schemas[name] = json!({"description":"Arbitrary JSON document"});
                    return reference;
                }
                self.schemas[name] = json!({"type":"object"});
                let mut props = json!({});
                for (key, r) in shape["members"].as_object().into_iter().flatten() {
                    let child = text(&r["shape"]);
                    let mut property = self.schema(child);
                    let mut field = wire(key, r);
                    if query {
                        field = self.serial_name(r, key);
                        let target = &self.model["shapes"][child];
                        if target["type"] == "list"
                            && (target["flattened"] == true || r["flattened"] == true)
                        {
                            field = self.serial_name(&target["member"], field);
                            property["xml"] = json!({"wrapped":false});
                            property["items"]["xml"] = json!({"name":field});
                        }
                    }
                    props[field] = property;
                }
                let mut entry =
                    json!({"type":"object","properties":props,"additionalProperties":false});
                if let Some(req) = shape["required"].as_array().filter(|r| !r.is_empty()) {
                    entry["required"] = req
                        .iter()
                        .map(text)
                        .map(|r| json!(wire(r, &shape["members"][r])))
                        .collect();
                }
                if shape["union"] == true {
                    entry["minProperties"] = json!(1);
                    entry["maxProperties"] = json!(1);
                }
                self.schemas[name] = entry;
                reference
            }
            "list" => {
                let mut out =
                    json!({"type":"array","items":self.schema(text(&shape["member"]["shape"]))});
                if query {
                    if out["items"]["xml"].is_null() {
                        out["items"]["xml"] =
                            json!({"name":self.serial_name(&shape["member"],"member")});
                    }
                    out["xml"] = json!({"wrapped":true});
                }
                bounded(out, &shape, "minItems", "maxItems")
            }
            "map" => bounded(
                json!({"type":"object","additionalProperties":self.schema(text(&shape["value"]["shape"]))}),
                &shape,
                "minProperties",
                "maxProperties",
            ),
            "string" => {
                let mut out = json!({"type":"string"});
                if shape["enum"].as_array().is_some_and(|a| !a.is_empty()) {
                    out["enum"] = shape["enum"].clone()
                }
                bounded(out, &shape, "minLength", "maxLength")
            }
            "integer" | "long" => bounded(json!({"type":"integer"}), &shape, "minimum", "maximum"),
            "float" | "double" => bounded(json!({"type":"number"}), &shape, "minimum", "maximum"),
            "boolean" => json!({"type":"boolean"}),
            "timestamp" if query => json!({"type":"string","format":"date-time"}),
            "timestamp" => {
                json!({"description":"Epoch seconds in JSON protocols","type":["number","string"]})
            }
            "blob" => json!({"type":"string","contentEncoding":"base64"}),
            other => {
                json!({"description":format!("{other} shape (not accepted by the simulator)")})
            }
        }
    }
}
