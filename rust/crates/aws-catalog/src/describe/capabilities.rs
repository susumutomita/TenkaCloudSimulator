//! Compact services.catalog summary. The separate descriptor route supplies
//! the operation, resource and shape details used by first-party clients.
use super::DESCRIPTORS_PATH;
use crate::{
    form::MAX_REQUEST_BYTES,
    route::Index,
    store::write::{MAX_DOCUMENT_BYTES, MAX_STORED_BYTES, MAX_TAGS_PER_RESOURCE},
};
use serde_json::{Value, json};
use std::collections::BTreeSet;

pub fn capabilities(index: &Index) -> Value {
    let mut versions = BTreeSet::new();
    let mut summaries = Vec::new();
    let mut enabled = serde_json::Map::new();
    let mut unavailable = serde_json::Map::new();
    for service in index.services() {
        let spec = service.definition();
        let (ready, pending) = super::advertised(service);
        if !pending.is_empty() {
            unavailable.insert(spec.model.clone(), json!(pending));
        }
        if ready.is_empty() {
            continue;
        }
        enabled.insert(spec.model.clone(), json!(ready));
        let model = service.model();
        versions.insert(model.source.version.as_str());
        summaries.push(json!({
            "model": spec.model,
            "title": spec.title,
            "serviceId": model.metadata.service_id,
            "protocol": model.metadata.protocol,
            "issues": spec.issues,
            "operations": ready.len(),
            "officialOperations": model.routes.len(),
        }));
    }
    let versions = versions.into_iter().collect::<Vec<_>>().join(" and ");
    json!({
        "services": summaries,
        "enabledOperations":enabled,
        "unavailableOperations":unavailable,
        "descriptors": DESCRIPTORS_PATH,
        "protocols": ["JSON 1.0", "JSON 1.1", "REST-JSON", "Query"],
        "routing": "X-Amz-Target prefix for JSON protocols; SigV4 credential-scope service for REST-JSON and Query (form POST to / with Action and Version, XML responses). Signatures are not verified; use dummy TCSIM credentials.",
        "state": "configuration metadata in provider-owned SQLite; no workload, data plane, network, OAuth or real AWS call",
        "reference": "/_simulator/docs/catalog.html",
        "model": format!("documentation-free subsets of the pinned official botocore {versions} service models (Apache-2.0)"),
        "requestBytes": MAX_REQUEST_BYTES,
        "documentBytes": MAX_DOCUMENT_BYTES,
        "storedBytes": MAX_STORED_BYTES,
        "tagsPerResource": MAX_TAGS_PER_RESOURCE,
        "idempotencyHours": 24,
        "unsupported": "official operations not listed per service return HTTP 501 UnknownOperationException; unsupported members return the operation's validation exception",
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn empty_index_has_no_advertised_services_or_model_versions() {
        let value = capabilities(&Index::new(vec![]).unwrap());
        assert_eq!(value["services"], json!([]));
        assert_eq!(
            value["model"],
            "documentation-free subsets of the pinned official botocore  service models (Apache-2.0)"
        );
        assert_eq!(value["descriptors"], "/_simulator/v1/catalog/aws");
        assert_eq!(value["requestBytes"], 262144);
        assert_eq!(value["documentBytes"], 65536);
        assert_eq!(value["storedBytes"], 33554432);
        assert_eq!(value["tagsPerResource"], 50);
        assert_eq!(value["idempotencyHours"], 24);
    }

    #[cfg(any(feature = "service-textract", feature = "all-services"))]
    #[test]
    fn counts_operations_separately_from_official_routes() {
        let index = Index::new(vec![crate::load("textract").unwrap()]).unwrap();
        let value = capabilities(&index);
        assert_eq!(
            value["services"],
            json!([{
                "model": "textract", "title": "Amazon Textract", "serviceId": "Textract",
                "protocol": "json", "issues": [183], "operations": 8, "officialOperations": 25,
            }])
        );
    }

    #[cfg(feature = "all-services")]
    #[test]
    fn effective_services_in_model_order_share_the_same_version() {
        let services = [
            "textract",
            "proton",
            "chime-sdk-voice",
            "emr-containers",
            "cleanroomsml",
            "codeconnections",
            "rds",
            "dms",
        ]
        .into_iter()
        .map(|name| crate::load(name).unwrap())
        .collect();
        let index = Index::new(services).unwrap();
        let value = capabilities(&index);
        let names = value["services"]
            .as_array()
            .unwrap()
            .iter()
            .map(|s| s["model"].as_str().unwrap())
            .collect::<Vec<_>>();
        assert_eq!(
            names,
            [
                "chime-sdk-voice",
                "cleanroomsml",
                "dms",
                "emr-containers",
                "proton",
                "rds",
                "textract"
            ]
        );
        assert_eq!(
            value["model"],
            "documentation-free subsets of the pinned official botocore 1.41.6 service models (Apache-2.0)"
        );
    }
}
