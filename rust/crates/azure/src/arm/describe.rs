//! The capability entry of the catalog. The full descriptors of the types are
//! in the reference of the console.
use super::{BASE, spec::ENGINE, store::RESOURCES};
use serde_json::{Value, json};
use tenka_sim_rules::azure::{SUBSCRIPTION, TENANT, groups::LOCATIONS};

pub fn capabilities() -> Value {
    let providers: Vec<Value> = ENGINE
        .providers
        .iter()
        .map(|p| {
            let types: Vec<Value> = p
                .types
                .iter()
                .map(|t| json!({"type": t.full, "title": t.spec.title}))
                .collect();
            json!({
                "namespace": p.namespace,
                "model": p.key,
                "apiVersion": p.version,
                "title": p.title,
                "issues": p.issues,
                "operations": p.operations.len(),
                "officialOperations": p.model.operations.len(),
                "types": types,
            })
        })
        .collect();
    json!({
        "providers": providers,
        "descriptors": "/_simulator/v1/catalog/azure",
        "subscription": SUBSCRIPTION,
        "tenant": TENANT,
        "locations": LOCATIONS,
        "endpoint": BASE,
        "reference": "/_simulator/docs/azure-catalog.html",
        "authorization": "Local configured Azure owner only (--cloud-storage-owner); not Azure RBAC or Entra ID",
        "operations": "long-running operations complete synchronously with provisioningState Succeeded; lists page with absolute nextLink URLs",
        "state": "configuration metadata in provider-owned SQLite, except that storage accounts are those of the local Blob and Queue services; the data planes of azureData hold content; no workload, network or real Azure call",
        "requestBytes": 256 << 10,
        "templateBytes": 1 << 20,
        "documentBytes": 64 << 10,
        "storedBytes": 32 << 20,
        "resources": RESOURCES,
        "unsupported": "official operations of each reviewed api-version not listed in the descriptors return HTTP 501 NotImplemented; unsupported members are refused with InvalidRequestContent",
        "model": "documentation-free subsets of github.com/Azure/azure-rest-api-specs (MIT) at the pinned commit in each provider source",
    })
}
