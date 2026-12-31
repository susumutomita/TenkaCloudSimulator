//! Pinned botocore subsets. An advertised route is not necessarily an
//! implemented operation. Keep both indexes for protocol-specific refusals.
use anyhow::{Result, ensure};
use serde::Deserialize;
use serde_json::Value;
use std::collections::BTreeMap;

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Model {
    pub source: Provenance,
    pub metadata: Metadata,
    pub routes: BTreeMap<String, Route>,
    pub operations: BTreeMap<String, Operation>,
    pub shapes: BTreeMap<String, Shape>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Provenance {
    pub package: String,
    pub version: String,
    pub file: String,
    pub sha256: String,
    pub license: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Metadata {
    pub api_version: String,
    pub endpoint_prefix: String,
    pub protocol: String,
    pub service_full_name: String,
    pub service_id: String,
    pub json_version: Option<String>,
    pub signing_name: Option<String>,
    pub target_prefix: Option<String>,
    pub global_endpoint: Option<String>,
    pub xml_namespace: Option<Value>,
}

#[derive(Deserialize, Eq, PartialEq)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Http {
    pub method: String,
    pub request_uri: String,
    pub response_code: Option<u16>,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Route {
    pub http: Http,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Operation {
    pub http: Http,
    pub input: Option<String>,
    pub output: Option<String>,
    pub errors: Vec<String>,
    pub endpoint: Option<Value>,
    pub paginator: Option<Value>,
    pub result_wrapper: Option<String>,
}

#[derive(Clone, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Shape {
    #[serde(default)]
    pub flattened: bool,
    #[serde(rename = "type")]
    pub kind: String,
    #[serde(default)]
    pub members: BTreeMap<String, Member>,
    pub member: Option<Member>,
    pub key: Option<Member>,
    pub value: Option<Member>,
    #[serde(default)]
    pub required: Vec<String>,
    #[serde(rename = "enum", default)]
    pub choices: Vec<String>,
    pub min: Option<f64>,
    pub max: Option<f64>,
    pub pattern: Option<String>,
    pub payload: Option<String>,
    pub error: Option<Value>,
    pub timestamp_format: Option<String>,
    pub location_name: Option<String>,
    #[serde(default)]
    pub exception: bool,
    #[serde(default)]
    pub document: bool,
    #[serde(default)]
    pub union: bool,
    #[serde(default)]
    pub sensitive: bool,
    #[serde(default)]
    pub streaming: bool,
    #[serde(default, rename = "box")]
    pub boxed: bool,
}

#[derive(Clone, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Member {
    #[serde(default)]
    pub flattened: bool,
    pub query_name: Option<String>,
    pub shape: String,
    pub location: Option<String>,
    pub location_name: Option<String>,
    #[serde(default)]
    pub idempotency_token: bool,
    #[serde(default)]
    pub host_label: bool,
    #[serde(default, rename = "jsonvalue")]
    pub json_value: bool,
    #[serde(default, rename = "box")]
    pub boxed: bool,
}

impl Model {
    pub fn signing_name(&self) -> &str {
        self.metadata
            .signing_name
            .as_deref()
            .filter(|v| !v.is_empty())
            .unwrap_or(&self.metadata.endpoint_prefix)
    }
    pub(super) fn validate(&self) -> Result<()> {
        let src = &self.source;
        ensure!(
            src.package == "botocore"
                && !src.version.is_empty()
                && src.sha256.len() == 64
                && src.sha256.bytes().all(|b| b.is_ascii_hexdigit())
                && !self.metadata.protocol.is_empty(),
            "missing official provenance or protocol"
        );
        for (name, op) in &self.operations {
            ensure!(
                self.routes
                    .get(name)
                    .is_some_and(|route| route.http == op.http),
                "inconsistent HTTP route for {name}"
            );
            for shape in op.input.iter().chain(&op.output).chain(&op.errors) {
                ensure!(
                    self.shapes.contains_key(shape),
                    "operation {name} references missing shape {shape}"
                );
            }
        }
        for (name, shape) in &self.shapes {
            for m in shape
                .members
                .values()
                .chain(&shape.member)
                .chain(&shape.key)
                .chain(&shape.value)
            {
                ensure!(
                    self.shapes.contains_key(&m.shape),
                    "shape {name} references missing shape {}",
                    m.shape
                );
            }
        }
        Ok(())
    }
}
