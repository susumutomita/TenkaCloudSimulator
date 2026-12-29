//! Partner OpenAPI references. Paths come from the same operation tables as
//! the Go providers, even when no owner has enabled a local account.
use serde_json::{Value, json};

#[path = "partners/rosa.rs"]
mod rosa;
#[path = "partners/vmware.rs"]
mod vmware;

include!(concat!(env!("OUT_DIR"), "/partner_operations.rs"));

pub(crate) fn document(name: &str) -> Option<Value> {
    let (model, file) = name.split_once('/')?;
    let (title, version, description) = match model {
        "rosa" => (
            "Red Hat OpenShift Service on AWS",
            "v1",
            format!("{ROSA_BOUNDS} Use the local owner session."),
        ),
        "vmware-cloud" => ("VMware Cloud on AWS", "vmc/api", VMWARE_BOUNDS.to_owned()),
        _ => return None,
    };
    if file == "index.json" {
        return Some(json!([{"title":title,"model":model}]));
    }
    if file.strip_suffix(".json") != Some(model) {
        return None;
    }
    let paths = if model == "rosa" {
        rosa::paths()
    } else {
        vmware::paths()
    };
    Some(json!({
        "openapi":"3.1.0",
        "info":{"title":title,"version":version,"description":description},
        "servers":[{"url":format!("/_simulator/providers/{model}")}],
        "paths":paths
    }))
}

fn fields(properties: Value, required: &[&str]) -> Value {
    json!({"type":"object","additionalProperties":false,"properties":properties,"required":required})
}

fn content(schema: &Value) -> Value {
    json!({"application/json":{"schema":schema}})
}

fn operation(name: &str, parameters: Vec<Value>, responses: Value, body: Option<&Value>) -> Value {
    let mut entry =
        json!({"operationId":name,"summary":name,"parameters":parameters,"responses":responses});
    if let Some(schema) = body {
        entry["requestBody"] = json!({"required":true,"content":content(schema)});
    }
    entry
}
