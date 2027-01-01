#[cfg(feature = "blob")]
pub mod blob;
pub const COMPONENT: &str = "azure";
/// The exercise identity that owns the local subscription and its account.
pub static OWNER: tenka_sim_core::setting::Setting =
    tenka_sim_core::setting::Setting::new("simulator-admin");
#[cfg(feature = "arm")]
pub mod arm;
pub mod dataplane;
#[cfg(feature = "arm")]
pub mod expression;
#[cfg(all(feature = "keyvault", not(target_family = "wasm")))]
pub mod keyvault;
#[cfg(feature = "queue")]
pub mod queue;
pub mod schema;
#[cfg(any(feature = "blob", feature = "queue", feature = "table"))]
mod storage;
#[cfg(any(feature = "blob", feature = "queue", feature = "table"))]
pub use storage::Error as StorageError;
#[cfg(feature = "table")]
pub mod table;

#[cfg(feature = "appconfig")]
pub mod appconfig;
