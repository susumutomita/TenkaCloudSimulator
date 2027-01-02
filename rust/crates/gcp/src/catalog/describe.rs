//! What the capabilities of the simulator say about these APIs. The web
//! crate serves the full descriptors and the reference documents.
use super::spec::SERVICES;
use crate::{NUMBER, PROJECT};
use serde_json::{Value, json};
use std::sync::LazyLock;
use tenka_sim_rules::gcp::catalog as rules;

pub fn capabilities() -> Value {
    static CAPABILITIES: LazyLock<Value> = LazyLock::new(|| {
        let apis: Vec<Value> = SERVICES
            .values()
            .map(|service| {
                let (name, api, model) = (service.name(), &service.api, service.summary());
                json!({
                    "name": name, "version": model.version, "title": api.title,
                    "issues": api.issues, "methods": api.bindings.len(),
                    "officialMethods": model.routes.len(),
                    "endpoint": format!("/_simulator/providers/gcp/{name}/{}", model.service_path),
                    "reference": format!("/_simulator/docs/gcp-catalog/{}.json", api.key),
                })
            })
            .collect();
        json!({
            "apis": apis, "descriptors": "/_simulator/v1/catalog/gcp",
            "project": PROJECT, "projectNumber": NUMBER,
            "locations": rules::LOCATIONS, "zones": rules::zones().collect::<Vec<_>>(),
            "endpoint": "/_simulator/providers/gcp/{api}/",
            "reference": "/_simulator/docs/gcp-catalog.html",
            "authorization": "Local configured project owner only; not Google IAM",
            "operations": "long-running operations complete synchronously, except the creation of a Managed Lustre instance, which never finishes; all stay readable through operations.get/list",
            "state": "configuration metadata in provider-owned SQLite; no workload, network, data plane or real Google Cloud call",
        })
    });
    CAPABILITIES.clone()
}
