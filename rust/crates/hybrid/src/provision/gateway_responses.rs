//! What the helper of a REST API is asked to do.
use super::{
    api_method::{
        INTEGRATION_RESPONSES, IntegrationResponse, Method, MethodResponse, OWN_RESPONSES, is_id,
        is_verb, read_responses, request_mapping,
    },
    document::decode,
    error::{Result, refuse},
    json,
    value::{Fields, is_null, string},
};
use std::collections::BTreeMap;
use tenka_sim_rules::cfn::Value;

/// Bounds what CloudFormation sends for the methods of one API. A message of SNS has at
/// most this size.
const RESPONSES_SIZE: usize = 256 << 10;

/// The resolved properties of a helper.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct GatewayResponses {
    pub rest_api_id: String,
    pub methods: Vec<MethodResponses>,
    pub stages: Vec<StageDeployment>,
    /// The generation of each deployment by its physical ID, for copies only.
    pub snapshots: BTreeMap<String, String>,
}

/// The responses of one method.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct MethodResponses {
    /// The address and the request mapping.
    pub method: Method,
    pub wanted: ResponseLists,
    pub before: ResponseLists,
}

/// The two lists of responses that a method has.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ResponseLists {
    pub method: Vec<MethodResponse>,
    pub integration: Vec<IntegrationResponse>,
}

/// Which deployment a stage serves.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct StageDeployment {
    pub stage_name: String,
    /// The one that the stage has for CloudFormation.
    pub first: String,
    /// The later one of the template, if there is one.
    pub deployment: String,
}

/// An ID that the emulator gave to a resource.
fn resolved(value: &Value) -> Result<String> {
    match string(value).filter(|id| is_id(id)) {
        Some(id) => Ok(id.to_owned()),
        None => refuse("invalid address in a REST API"),
    }
}

fn response_lists(part: &Value) -> Result<ResponseLists> {
    let (own, inner) = (part.at(OWN_RESPONSES), part.at(INTEGRATION_RESPONSES));
    let (method, integration) = read_responses(own, inner, true, true)?;
    Ok(ResponseLists {
        method,
        integration,
    })
}

/// Checks the resolved properties of a helper. Methods and stages have a fixed order.
pub fn parse_method_responses(data: &[u8]) -> Result<GatewayResponses> {
    if data.len() > RESPONSES_SIZE || json::parse(data).is_none() {
        return refuse("invalid or oversized responses of API methods");
    }
    let properties = decode(data)?;
    let mut result = GatewayResponses {
        rest_api_id: resolved(properties.at("RestApiId"))?,
        ..GatewayResponses::default()
    };
    for own in properties.at("Methods").fields().values() {
        let mut method = Method {
            rest_api_id: result.rest_api_id.clone(),
            resource_id: resolved(own.at("ResourceId"))?,
            http_method: own.at("HttpMethod").text().into(),
            ..Method::default()
        };
        if !is_verb(&method.http_method) {
            return refuse("invalid address in a REST API");
        }
        if let Value::Object(integration) = own.at("Integration") {
            method.integration = request_mapping(integration)?;
        }
        result.methods.push(MethodResponses {
            method,
            wanted: response_lists(own.at("Wanted"))?,
            before: response_lists(own.at("Before"))?,
        });
    }
    let deployments = properties.at("Deployments").object();
    for own in deployments.into_iter().flat_map(BTreeMap::values) {
        let id = resolved(own.at("Id"))?;
        if let Some(generation) = own.fields().get("Snapshot") {
            result.snapshots.insert(id, resolved(generation)?);
        }
    }
    for own in properties.at("Stages").fields().values() {
        let later = own.at("Deployment");
        let stage = StageDeployment {
            stage_name: resolved(own.at("StageName"))?,
            first: resolved(own.at("First"))?,
            deployment: if is_null(later) {
                String::new()
            } else {
                resolved(later)?
            },
        };
        if deployments.is_none() && !stage.deployment.is_empty() {
            let copy = stage.deployment.clone();
            result.snapshots.insert(copy, "legacy".into());
        }
        result.stages.push(stage);
    }
    Ok(result)
}
