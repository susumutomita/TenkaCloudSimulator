//! The Query reference uses a fragment per Action, all sent to POST /.
use super::{Catalog, Value, json, text};
mod form;

fn xml(description: &str, schema: &str) -> Value {
    json!({"description":description,"content":{"text/xml":{"schema":{"$ref":format!("#/components/schemas/{schema}")}}}})
}

impl Catalog {
    pub(super) fn query_paths(&mut self, ops: &[Value]) -> Value {
        let ec2 = self.model["metadata"]["protocol"] == "ec2";
        if ec2 {
            self.model["metadata"]["protocol"] = json!("query");
        }
        let meta = &self.model["metadata"];
        let ns = &meta["xmlNamespace"];
        let namespace = ns.as_str().unwrap_or_else(|| text(&ns["uri"]));
        let namespace = if ec2 && !namespace.is_empty() {
            format!("{}/", namespace.strip_suffix('/').unwrap_or(namespace))
        } else {
            namespace.to_owned()
        };
        let service = meta["signingName"]
            .as_str()
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| text(&meta["endpointPrefix"]))
            .to_owned();
        let model = text(&self.spec["Model"]).to_owned();
        let tag = text(&self.spec["Title"]).to_owned();
        self.schemas["ResponseMetadata"] =
            json!({"type":"object","properties":{"RequestId":{"type":"string"}}});
        self.schemas["ErrorResponse"] = json!({
            "type":"object","xml":{"name":"ErrorResponse","namespace":namespace},
            "properties":{
                "Error":{"type":"object","properties":{
                    "Type":{"type":"string","enum":["Sender","Receiver"]},
                    "Code":{"type":"string"},"Message":{"type":"string"}
                }},
                "RequestId":{"type":"string"}
            }
        });
        let extra = if model == "autoscaling" {
            "ValidationError, "
        } else {
            ""
        };
        let failure = |description: &str| xml(description, "ErrorResponse");
        let mut paths = json!({});
        for op in ops {
            let action = text(&op["Name"]);
            let official = self.model["operations"][action].clone();
            let (mut form, mut example) = self.form(action, text(&official["input"]), ec2);
            let help = if model == "redshift" && action == "DescribeTags" {
                redshift_tags(&mut form, &mut example)
            } else {
                ""
            };
            self.schemas[format!("{action}Request")] = form;
            let wrapper = text(&official["resultWrapper"]);
            let output = text(&official["output"]);
            let title = format!("{action}Response");
            let mut response = json!({
                "type":"object","title":title,
                "properties":{"ResponseMetadata":{"$ref":"#/components/schemas/ResponseMetadata"}},
                "xml":{"name":title,"namespace":namespace}
            });
            if !output.is_empty() {
                self.schema(output);
                let reference = format!("#/components/schemas/{output}");
                if wrapper.is_empty() {
                    response["allOf"] = json!([{"$ref":reference}]);
                } else {
                    response["properties"][wrapper] =
                        json!({"$ref":reference,"xml":{"name":wrapper}});
                }
            }
            self.schemas[&title] = response;
            let holds = if wrapper.is_empty() {
                String::new()
            } else {
                format!("the {wrapper} element and ")
            };
            let description = format!(
                concat!(
                    "POST / with a form-encoded body (the #Action fragment only names this entry and is not sent). ",
                    "Form fields follow the official Query serialization: structure members joined with \".\", ",
                    "list elements numbered from 1 under their element name (for example Tags.Tag.1.Key), ",
                    "map entries as entry.N.key and entry.N.value, and an empty list as an empty field. ",
                    "The response is an XML {} holding {}ResponseMetadata/RequestId; errors are ErrorResponse/Error/Code with the official error code.{}"
                ),
                title, holds, help
            );
            paths[format!("/#Action={action}")] = json!({"post":{
                "operationId":format!("{model}{action}"),"tags":[tag],"summary":action,"description":description,
                "parameters":[{
                    "name":"X-Simulator-Service","in":"header","required":true,
                    "description":format!("Routes this unsigned first-party request to {tag}; without it an unsigned form POST is not routed here. SDKs use the SigV4 credential scope instead."),
                    "schema":{"type":"string","enum":[service],"default":service},"example":service
                }],
                "requestBody":{"required":true,"content":{"application/x-www-form-urlencoded":{
                    "schema":{"$ref":format!("#/components/schemas/{action}Request")},"example":example
                }}},
                "responses":{
                    "200":xml(&format!("XML {title} with the projected official output shape."),&title),
                    "400":failure(&format!("Modeled fault or common Query error ({extra}InvalidParameterValue, InvalidAction, MissingAction, MissingParameter, MalformedQueryString).")),
                    "403":failure("AccessDenied from local identity policy evaluation."),
                    "404":failure("Modeled not-found fault."),
                    "501":failure("UnknownOperationException: official operation not implemented by the simulator.")
                }
            }});
        }
        if ec2 {
            self.model["metadata"]["protocol"] = json!("ec2");
        }
        paths
    }
}

fn redshift_tags(form: &mut Value, example: &mut Value) -> &'static str {
    let props = form["properties"].as_object_mut().unwrap();
    for key in ["ResourceType", "MaxRecords", "Marker"] {
        props.remove(key);
    }
    let name = props.get_mut("ResourceName").unwrap();
    name["pattern"] = json!(
        "^arn:aws:redshift:[a-z0-9-]+:[0-9]{12}:(cluster|parametergroup|subnetgroup):[A-Za-z0-9-]+$"
    );
    name["description"] = json!(
        "ARN of one stored Redshift cluster, parameter group, or subnet group in the selected local Region."
    );
    form["required"]
        .as_array_mut()
        .unwrap()
        .push(json!("ResourceName"));
    example["ResourceName"] =
        json!("arn:aws:redshift:us-east-1:000000000000:parametergroup:fixture-params");
    concat!(
        " DescribeTags reads a single local ResourceName ARN. The sample parameter group is not pre-created. To try it, ",
        "first use CreateClusterParameterGroup in us-east-1 with ParameterGroupName=fixture-params, ParameterGroupFamily=redshift-1.0, ",
        "and Description=Local tag fixture. Optionally add Tags.Tag.1.Key=purpose and Tags.Tag.1.Value=demo to see a nonempty result. ",
        "Otherwise replace ResourceName with an existing local cluster, parameter group, or subnet group ARN in the same local Region."
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    fn catalog(protocol: &str) -> Catalog {
        Catalog {
            spec: json!({"Model":"sample","Title":"Sample"}),
            schemas: json!({}),
            model: json!({
                "metadata":{"protocol":protocol,"xmlNamespace":{"uri":"https://example.test"},"apiVersion":"2026-01-01","endpointPrefix":"sample"},
                "operations":{"List":{"input":"Message","output":"Message"}},
                "shapes":{
                    "Message":{"type":"structure","members":{
                        "Names":{"shape":"Names","locationName":"names","queryName":"NamesInput"},
                        "Id":{"shape":"Text","locationName":"id"}
                    },"required":["Id","Names"]},
                    "Names":{"type":"list","flattened":true,"member":{"shape":"Text","locationName":"name"}},
                    "Text":{"type":"string"}
                }
            }),
        }
    }

    #[test]
    fn renamed_list_uses_own_key_for_empty_value() {
        let mut api = catalog("query");
        api.query_paths(&[json!({"Name":"List"})]);
        let request = &api.schemas["ListRequest"];
        assert_eq!(request["properties"]["names"]["const"], "");
        assert_eq!(
            request["patternProperties"][r"^name\.[1-9][0-9]*$"]["type"],
            "string"
        );
        assert_eq!(request["required"], json!(["Action", "Version", "id"]));
    }

    #[test]
    fn ec2_renames_only_the_request_side_of_a_shared_shape() {
        let mut api = catalog("ec2");
        api.query_paths(&[json!({"Name":"List"})]);
        let request = &api.schemas["ListRequest"];
        assert_eq!(
            request["patternProperties"][r"^NamesInput\.[1-9][0-9]*$"]["type"],
            "string"
        );
        assert_eq!(request["required"], json!(["Action", "Version", "Id"]));
        assert_eq!(
            api.schemas["Message"]["properties"]["name"]["xml"]["wrapped"],
            false
        );
        assert_eq!(
            api.schemas["ListResponse"]["xml"]["namespace"],
            "https://example.test/"
        );
    }
}
