#[cfg(feature = "blob")]
pub mod blob;
pub const COMPONENT: &str = "azure";
#[cfg(feature = "arm")]
pub mod arm;
pub mod dataplane;
#[cfg(feature = "arm")]
pub mod expression;
#[cfg(feature = "queue")]
pub mod queue;
pub mod schema;
#[cfg(any(feature = "queue", feature = "table"))]
mod storage;
#[cfg(feature = "table")]
pub mod table;

#[cfg(feature = "appconfig")]
pub mod appconfig;
