//! REST-JSON catalog operations. The SDK model describes the transport;
//! only operations selected by the local service definition are exposed.
mod media;
mod responses;

use super::{Catalog, shape::wire, text};
use serde_json::{Value, json};

fn fixed(name: &str, location: &str, value: &str, description: &str) -> Value {
    json!({"name":name,"in":location,"required":true,"example":value,"description":description,
        "schema":{"type":"string","enum":[value],"default":value}})
}

// A URI fragment keeps distinct operations on the same path and method
// separate in OpenAPI. The actual selector is sent as a query parameter.
fn route(uri: &str, params: &mut Vec<Value>) -> String {
    let (path, query) = uri.split_once('?').unwrap_or((uri, ""));
    let mut path = path.replace("+}", "}");
    if !query.is_empty() {
        path.push('#');
        path.push_str(query);
        for pair in query.split('&') {
            let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
            params.push(fixed(
                name,
                "query",
                value,
                "Selects this operation among those on the same path.",
            ));
        }
    }
    path
}

impl Catalog {
    pub(super) fn rest_paths(&mut self, ops: &[Value]) -> Value {
        let model = text(&self.spec["Model"]).to_owned();
        let meta = &self.model["metadata"];
        let service = match text(&meta["signingName"]) {
            "" => text(&meta["endpointPrefix"]),
            name => name,
        };
        let routing = fixed(
            "X-Simulator-Service",
            "header",
            service,
            "Routes an unsigned first-party request; SDKs use the SigV4 credential scope instead.",
        );
        let mut paths = json!({});
        for op in ops {
            let name = text(&op["Name"]);
            let official = &self.model["operations"][name];
            let mut params = vec![routing.clone()];
            let path = route(text(&official["http"]["requestUri"]), &mut params);
            let method = text(&official["http"]["method"]).to_ascii_lowercase();
            let input = text(&official["input"]).to_owned();
            let output = text(&official["output"]).to_owned();
            let mut entry = json!({
                "operationId":format!("{model}{name}"),
                "tags":[self.spec["Title"]],
                "summary":name,
                "responses":responses::descriptions(&model,name,official,&self.model["shapes"])
            });
            if model == "bedrock" && op["Resource"] == "foundationModel" {
                entry["description"] = json!(
                    "Reads local model aliases explicitly mapped by the operator. Only modelId and the request Region’s modelArn are returned. No vendor, lifecycle, model availability or execution is inferred. Filters are unsupported."
                );
            }
            if !input.is_empty() {
                self.rest_input(&input, op, &mut params, &mut entry);
            }
            entry["parameters"] = Value::Array(params);
            if !output.is_empty() {
                entry["responses"]["200"]["content"] = self.output_content(&output);
            }
            paths[path][method] = entry;
        }
        if model == "kinesisvideo" {
            media::add_paths(&mut paths, text(&self.spec["Title"]));
        }
        paths
    }

    fn rest_input(&mut self, input: &str, op: &Value, params: &mut Vec<Value>, entry: &mut Value) {
        let shape = self.model["shapes"][input].clone();
        let mut props = json!({});
        let mut required = Vec::new();
        let mut payload = None;
        let mut members: Vec<_> = shape["members"].as_object().into_iter().flatten().collect();
        members.sort_unstable_by_key(|(name, _)| *name);
        for (name, member) in members {
            let field = match text(&member["locationName"]) {
                "" => name.as_str(),
                wire_name => wire_name,
            };
            let target = text(&member["shape"]);
            match text(&member["location"]) {
                "uri" => {
                    let field = field.strip_suffix('+').unwrap_or(field);
                    params.push(json!({
                        "name":field, "in":"path", "required":true, "schema":self.schema(target)
                    }));
                }
                "querystring" => {
                    // Local Bedrock discovery cannot filter the operator's aliases.
                    if self.spec["Model"] != "bedrock" || op["Name"] != "ListFoundationModels" {
                        params.push(json!({
                            "name":field, "in":"query", "schema":self.schema(target)
                        }));
                    }
                }
                "header" => params.push(json!({
                    "name":field, "in":"header", "schema":self.schema(target)
                })),
                "" | "body" if name == text(&shape["payload"]) => {
                    payload = Some(self.payload_content(target));
                }
                "" | "body" => {
                    props[field] = self.schema(target);
                    if shape["required"]
                        .as_array()
                        .is_some_and(|names| names.iter().any(|n| n == name))
                    {
                        required.push(field);
                    }
                }
                _ => {}
            }
        }
        if let Some(content) = payload {
            entry["requestBody"] = json!({"content":content});
        } else if props.as_object().is_some_and(|p| !p.is_empty()) {
            let mut media = json!({"schema":{"type":"object","properties":props}});
            if !required.is_empty() {
                media["schema"]["required"] = json!(required);
            }
            match (text(&self.spec["Model"]), text(&op["Name"])) {
                ("sesv2", "SendEmail") => {
                    entry["description"] = json!(
                        "Verify the local owned.test domain in this region first. Accepted messages addressed to inbox@inbox.ses.test can be downloaded from the team operator's local inbox."
                    );
                    media["example"] = json!({
                        "FromEmailAddress":"sender@owned.test",
                        "Destination":{"ToAddresses":["inbox@inbox.ses.test"]},
                        "Content":{"Simple":{
                            "Subject":{"Data":"Local greeting"},
                            "Body":{"Text":{"Data":"Hello from the local inbox."}}
                        }}
                    });
                }
                ("chatbot", _) if required.is_empty() && op["Kind"] != "update" => {
                    media["example"] = json!({})
                }
                ("resource-explorer-2", "Search") => {
                    media["example"] = json!({"QueryString":"service:s3"})
                }
                ("resource-explorer-2", "ListResources") => {
                    media["example"] = json!({"Filters":{"FilterString":"service:s3"}})
                }
                _ => {}
            }
            entry["requestBody"] = json!({"content":{"application/json":media}});
        }
    }

    // Payloads represent the entire request or response, not an envelope.
    fn payload_content(&mut self, target: &str) -> Value {
        match text(&self.model["shapes"][target]["type"]) {
            "blob" => {
                json!({"application/octet-stream":{"schema":{"type":"string","format":"binary"}}})
            }
            "string" => json!({"text/plain":{"schema":{"type":"string"}}}),
            _ => json!({"application/json":{"schema":self.schema(target)}}),
        }
    }

    fn output_content(&mut self, output: &str) -> Value {
        let shape = self.model["shapes"][output].clone();
        let payload = text(&shape["payload"]);
        if !payload.is_empty() {
            return self.payload_content(text(&shape["members"][payload]["shape"]));
        }
        let mut props = json!({});
        for (name, member) in shape["members"].as_object().into_iter().flatten() {
            if matches!(text(&member["location"]), "" | "body") {
                props[wire(name, member)] = self.schema(text(&member["shape"]));
            }
        }
        json!({"application/json":{"schema":{"type":"object","properties":props}}})
    }
}
