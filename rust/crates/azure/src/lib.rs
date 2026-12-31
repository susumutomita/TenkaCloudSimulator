pub const COMPONENT: &str = "azure";
#[cfg(feature = "resource-groups")]
pub mod resource_groups;
pub mod schema;

#[cfg(feature = "appconfig")]
pub mod appconfig;
