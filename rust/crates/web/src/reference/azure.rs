//! OpenAPI 3.1 projection of the reviewed ARM operations, as in
//! internal/azure/arm/openapi.go. Paths are the official templates, including
//! enum-valued type segments such as {recordType}, not individual bound routes.
mod schema;
use schema::Schemas;
use serde_json::{Value, json};

struct Provider {
    name: &'static str,
    title: &'static str,
    namespace: &'static str,
    version: &'static str,
    bounds: &'static str,
    model: &'static str,
    operations: usize,
    official: usize,
}
include!(concat!(env!("OUT_DIR"), "/azure.rs"));

pub(crate) fn document(name: &str) -> Option<Value> {
    let model = name.strip_prefix("azure-catalog/")?.strip_suffix(".json")?;
    if model == "index" {
        return Some(Value::Array(
            PROVIDERS.iter().map(Provider::index_entry).collect(),
        ));
    }
    PROVIDERS
        .iter()
        .find(|p| p.name == model)
        .map(Provider::openapi)
}

// Query names explicitly enabled by the provider's binding or handler.
// Official optional parameters outside this set are not advertised.
fn accepted(id: &str, name: &str) -> bool {
    let names: &[&str] = match id {
        "ConfigurationStores_List" | "ConfigurationStores_ListByResourceGroup" => &["$skipToken"],
        "EventHubs_ListByNamespace" | "Queues_ListByNamespace" => &["$skip", "$top"],
        "Vaults_ListByResourceGroup"
        | "Vaults_ListBySubscription"
        | "Zones_List"
        | "Zones_ListByResourceGroup"
        | "PrivateZones_List"
        | "PrivateZones_ListByResourceGroup"
        | "VirtualNetworkLinks_List"
        | "ResourceGroups_List"
        | "DeploymentOperations_List" => &["$top"],
        "RecordSets_ListAllByDnsZone"
        | "RecordSets_ListByDnsZone"
        | "RecordSets_ListByType"
        | "RecordSets_List" => &["$top", "$recordsetnamesuffix"],
        "Workspaces_Delete" => &["force"],
        "Deployments_ListByResourceGroup" => &["$filter", "$top"],
        "BlobContainers_List" | "Queue_List" => &["$maxpagesize", "$filter"],
        "AppServicePlans_List" => &["detailed"],
        _ => &[],
    };
    names.iter().any(|n| n.eq_ignore_ascii_case(name))
}

const ERRORS: &[(&str, &str)] = &[
    (
        "400",
        "ARM error envelope: InvalidRequestContent, InvalidApiVersionParameter, MissingApiVersionParameter, LocationNotAvailableForResourceType, PropertyChangeNotAllowed or a reviewed semantic code.",
    ),
    (
        "401",
        "AuthenticationFailed: a valid simulator access token is required.",
    ),
    (
        "403",
        "AuthorizationFailed for a subscription or subject other than the configured local owner.",
    ),
    (
        "404",
        "ResourceNotFound, ResourceGroupNotFound or ParentResourceNotFound.",
    ),
    (
        "409",
        "Conflict, QuotaExceeded, InvalidResourceLocation or an in-use reference.",
    ),
    (
        "412",
        "PreconditionFailed: the condition of an If-Match or If-None-Match header does not hold.",
    ),
];

impl Provider {
    fn index_entry(&self) -> Value {
        json!({
            "model": self.name,
            "title": format!("{} ({} {})",self.title,self.namespace,self.version),
            "operations": self.operations,
            "official": self.official
        })
    }

    fn openapi(&self) -> Value {
        let model: Value = serde_json::from_str(self.model).expect("validated ARM model");
        let mut schemas = Schemas::new(&model["definitions"]);
        let mut paths = json!({});
        for (id, op) in model["operations"].as_object().unwrap() {
            let path = op["path"].as_str().unwrap();
            let method = op["method"].as_str().unwrap().to_ascii_lowercase();
            paths[path][method] = self.operation(id, op, &mut schemas);
        }
        let description = format!(
            "Bounded simulator subset of the official {} api-version {} swagger. Every other official operation of this api-version returns HTTP 501 NotImplemented. {}",
            self.namespace, self.version, self.bounds
        );
        json!({
            "openapi":"3.1.0",
            "info":{"title":format!("{} ({}, simulator catalog)",self.title,self.namespace),"version":self.version,"description":description},
            "servers":[{"url":"/_simulator/providers/azure-arm","description":"This simulator only"}],
            "tags":[{"name":self.title,"description":description}],
            "paths":paths,
            "components":{"schemas":schemas.output},
            "x-simulator-source":model["source"]
        })
    }

    fn operation(&self, id: &str, op: &Value, schemas: &mut Schemas<'_>) -> Value {
        let mut parameters = Vec::new();
        let mut body = None;
        for p in op["parameters"].as_array().unwrap() {
            let name = p["name"].as_str().unwrap();
            let location = p["in"].as_str().unwrap();
            let required = p["required"] == true;
            let mut schema = json!({"type":"string"});
            let required = match location {
                "path" => {
                    if name == "subscriptionId" {
                        schema["default"] = json!("00000000-0000-4000-8000-000000000001");
                    }
                    if p["enum"].as_array().is_some_and(|a| !a.is_empty()) {
                        schema["enum"] = p["enum"].clone();
                    }
                    true
                }
                "header" => false,
                "query" if name == "api-version" => {
                    schema["enum"] = json!([self.version]);
                    schema["default"] = json!(self.version);
                    true
                }
                "query" if accepted(id, name) => {
                    if let Some(kind) = p["type"].as_str().filter(|s| !s.is_empty()) {
                        schema["type"] = json!(kind);
                    }
                    required
                }
                "body" => {
                    let content = schemas.content(p["schema"].as_str().unwrap());
                    body = Some(json!({"required":required,"content":content}));
                    continue;
                }
                _ => continue,
            };
            parameters.push(json!({"name":name,"in":location,"required":required,"schema":schema}));
        }
        let mut responses = json!({});
        for &(code, text) in ERRORS {
            responses[code] = json!({"description":text});
        }
        for (code, reference) in op["responses"].as_object().unwrap() {
            if code == "default" {
                continue;
            }
            let mut response = json!({"description":format!("Official {code} response.")});
            if let Some(name) = reference.as_str().filter(|s| !s.is_empty()) {
                response["content"] = schemas.content(name);
            }
            responses[code] = response;
        }
        let mut operation = json!({"operationId":id,"tags":[self.title],"summary":id,"parameters":parameters,"responses":responses});
        if op["longRunning"] == true {
            operation["description"] = json!(
                "Long-running in Azure; the simulator completes it synchronously with provisioningState Succeeded."
            );
        }
        if let Some(body) = body {
            operation["requestBody"] = body;
        }
        operation
    }
}

mod descriptors;
pub(crate) use descriptors::descriptors;
