#[cfg(feature = "blob")]
pub mod blob;
pub const COMPONENT: &str = "azure";
/// The exercise identity that owns the local subscription and its account.
pub static OWNER: tenka_sim_core::setting::Setting =
    tenka_sim_core::setting::Setting::new("simulator-admin");
pub mod dataplane;
#[cfg(feature = "resource-groups")]
pub mod expression;
#[cfg(all(feature = "keyvault", not(target_family = "wasm")))]
pub mod keyvault;
#[cfg(feature = "queue")]
pub mod queue;
#[cfg(feature = "resource-groups")]
pub mod resource_groups;
pub mod schema;
#[cfg(any(feature = "blob", feature = "queue", feature = "table"))]
mod storage;
#[cfg(any(feature = "blob", feature = "queue", feature = "table"))]
pub use storage::Error as StorageError;
#[cfg(feature = "table")]
pub mod table;

#[cfg(feature = "appconfig")]
pub mod appconfig;
#[cfg(feature = "workspaces")]
pub mod workspaces;

#[cfg(any(feature = "resource-groups", feature = "workspaces"))]
fn append_provider(
    catalog: &mut serde_json::Value,
    provider: serde_json::Value,
    operations: &[&str],
) {
    use serde_json::{Value, json};
    use tenka_sim_rules::azure::{SUBSCRIPTION, TENANT};
    catalog["endpoint"] = json!("/_simulator/providers/azure-arm");
    catalog["subscription"] = json!(SUBSCRIPTION);
    catalog["tenant"] = json!(TENANT);
    catalog["availability"] = json!("partial");
    for (key, items) in [
        (
            "operations",
            operations.iter().map(|op| json!(op)).collect::<Vec<_>>(),
        ),
        ("providers", vec![provider]),
    ] {
        if let Some(values) = catalog[key].as_array_mut() {
            values.extend(items)
        } else {
            catalog[key] = Value::Array(items);
        }
    }
}
