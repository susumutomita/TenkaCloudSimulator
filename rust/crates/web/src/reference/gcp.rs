//! Project a reviewed Google discovery model into the OpenAPI 3.1 subset
//! documented by internal/gcp/catalog/openapi.go.
use serde_json::{Value, json};

include!(concat!(env!("OUT_DIR"), "/gcp/gcp_models.rs"));

pub(crate) fn document(name: &str) -> Option<Value> {
    let file = name.strip_prefix("gcp-catalog/")?;
    let data: Value = serde_json::from_str(model(file)?).expect("embedded discovery JSON");
    Some(if file == "index.json" {
        data
    } else {
        open_api(&data)
    })
}

fn open_api(model: &Value) -> Value {
    let api = &model["api"];
    let title = api["title"].as_str().unwrap();
    let name = model["name"].as_str().unwrap();
    let description = format!(
        "Bounded simulator subset of the official {} ({}) discovery document. Every other official method returns HTTP 501 UNIMPLEMENTED. {}",
        model["title"].as_str().unwrap(),
        model["version"].as_str().unwrap(),
        api["bounds"].as_str().unwrap()
    );
    let mut paths = json!({});
    let mut schemas = json!({});
    for (id, method) in model["methods"].as_object().unwrap() {
        let flat = method["flatPath"]
            .as_str()
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| method["path"].as_str().unwrap());
        let path = format!(
            "/{}{flat}",
            model["servicePath"].as_str().unwrap_or_default()
        );
        let verb = method["httpMethod"].as_str().unwrap().to_ascii_lowercase();
        let mut op = json!({
            "operationId":format!("{name}.{id}"),"tags":[title],"summary":id,
            "parameters": parameters(model,id,flat,method),
            "responses":{
                "200":{"description":"Stored resource, list or long-running operation."},
                "400":{"description":"INVALID_ARGUMENT or FAILED_PRECONDITION google.rpc.Status."},
                "403":{"description":"PERMISSION_DENIED for a project or subject other than the configured owner."},
                "404":{"description":"NOT_FOUND."},
                "409":{"description":"ALREADY_EXISTS or ABORTED."}
            }
        });
        for field in ["request", "response"] {
            if let Some(schema) = method[field].as_str().filter(|s| !s.is_empty()) {
                let content =
                    json!({"application/json":{"schema":reference(model,schema,&mut schemas)}});
                if field == "request" {
                    op["requestBody"] = json!({"content":content});
                } else {
                    op["responses"]["200"] =
                        json!({"description":"Successful response.","content":content});
                }
            }
        }
        paths[path][verb] = op;
    }
    json!({
        "openapi":"3.1.0",
        "info":{"title":format!("{title} (simulator catalog)"),"version":model["version"],"description":description},
        "servers":[{"url":format!("/_simulator/providers/gcp/{name}"),"description":"This simulator only"}],
        "tags":[{"name":title,"description":description}],
        "paths":paths,"components":{"schemas":schemas},"x-simulator-source":model["source"]
    })
}

fn parameters(model: &Value, id: &str, flat: &str, method: &Value) -> Vec<Value> {
    let mut params = Vec::new();
    for part in flat.split('{').skip(1) {
        let Some((name, _)) = part.split_once('}') else {
            continue;
        };
        if name.is_empty() || !name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_') {
            continue;
        }
        let mut p = json!({"name":name,"in":"path","required":true,"schema":{"type":"string"}});
        if model["name"] == "compute"
            && model["version"] == "v1"
            && model["api"]["reads"][id] == true
        {
            match name {
                "project" => p["example"] = json!("tenkacloud-local"),
                "interconnectLocation" => p["example"] = json!("kix-zone1-1791"),
                "interconnectRemoteLocation" => p["example"] = json!("aws-eqos1"),
                _ => {}
            }
        }
        params.push(p);
    }
    if let Some(parameters) = method["parameters"].as_object() {
        for (name, p) in parameters {
            if p["location"] != "query" {
                continue;
            }
            let kind = p["type"]
                .as_str()
                .filter(|s| !s.is_empty())
                .unwrap_or("string");
            let mut schema = json!({"type":kind});
            if name == "view" && model["api"]["views"][id] == true {
                schema["enum"] = p["enum"].clone();
            }
            params.push(
                json!({"name":name,"in":"query","required":p["required"]==true,"schema":schema}),
            );
        }
    }
    params
}

fn reference(model: &Value, name: &str, schemas: &mut Value) -> Value {
    if schemas.get(name).is_none() {
        // A schema can reference itself. Reserve its name before descending.
        schemas[name] = json!({});
        let mut definition = property(model, &model["schemas"][name], schemas);
        if let Some(fields) = model["api"]["unsupported"][name].as_array()
            && let Some(props) = definition["properties"].as_object_mut()
        {
            for field in fields {
                props.remove(field.as_str().unwrap());
            }
        }
        schemas[name] = definition;
    }
    json!({"$ref":format!("#/components/schemas/{name}")})
}

fn property(model: &Value, p: &Value, schemas: &mut Value) -> Value {
    if let Some(name) = p["$ref"].as_str() {
        return reference(model, name, schemas);
    }
    let mut out = match p["type"].as_str() {
        Some("object") => {
            let mut object = json!({"type":"object"});
            if let Some(props) = p["properties"].as_object() {
                let mut fields = json!({});
                for (name, child) in props {
                    fields[name] = property(model, child, schemas);
                }
                object["properties"] = fields;
                object["additionalProperties"] = json!(false);
            } else if let Some(child) = p.get("additionalProperties") {
                object["additionalProperties"] = property(model, child, schemas);
            }
            object
        }
        Some("array") => json!({"type":"array","items":property(model,&p["items"],schemas)}),
        Some("string" | "boolean" | "integer" | "number") => {
            let mut scalar = json!({"type":p["type"]});
            if let Some(format) = p["format"].as_str().filter(|s| !s.is_empty()) {
                if matches!(format, "int64" | "uint64") {
                    scalar["type"] = json!("string");
                }
                scalar["format"] = json!(format);
            }
            if p["enum"].as_array().is_some_and(|v| !v.is_empty()) {
                scalar["enum"] = p["enum"].clone();
            }
            scalar
        }
        _ => json!({"description":"Any JSON value"}),
    };
    if p["readOnly"] == true {
        out["readOnly"] = json!(true);
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn listing_index_and_rendered_methods_agree() {
        let index = document("gcp-catalog/index.json").unwrap();
        let list = index.as_array().unwrap();
        assert_eq!(list.len() + 1, FILES.len());
        assert!(FILES.windows(2).all(|pair| pair[0] < pair[1]));
        for api in list {
            let file = format!("{}.json", api["model"].as_str().unwrap());
            assert!(FILES.contains(&file.as_str()));
            let doc = document(&format!("gcp-catalog/{file}")).unwrap();
            let count: usize = doc["paths"]
                .as_object()
                .unwrap()
                .values()
                .map(|v| v.as_object().unwrap().len())
                .sum();
            assert_eq!(api["methods"], count, "{file}");
            assert!(api["official"].as_u64().unwrap() >= count as u64);
        }
        assert!(document("gcp-catalog/unknown.json").is_none());
        assert!(document("other/index.json").is_none());
    }

    #[test]
    fn gateway_uses_reviewed_fields_and_view() {
        let doc = document("gcp-catalog/apigateway.v1.json").unwrap();
        let config = &doc["components"]["schemas"]["ApigatewayApiConfig"]["properties"];
        assert!(config.get("openapiDocuments").is_some());
        assert!(config.get("grpcServices").is_none());
        let params = &doc["paths"]["/v1/projects/{projectsId}/locations/{locationsId}/apis/{apisId}/configs/{configsId}"]
            ["get"]["parameters"];
        let view = params
            .as_array()
            .unwrap()
            .iter()
            .find(|p| p["name"] == "view")
            .unwrap();
        assert_eq!(
            view["schema"]["enum"],
            json!(["CONFIG_VIEW_UNSPECIFIED", "BASIC", "FULL"])
        );
    }
}

mod descriptors;
pub(crate) use descriptors::descriptors;
