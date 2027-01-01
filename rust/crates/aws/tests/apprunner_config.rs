// Keep the existing integration target runnable until the shared catalog and
// rules exports land. Only the real service and its own rules are compiled here.
extern crate alloc;
extern crate self as tenka_sim_rules;
#[path = "../../rules/src/aws/apprunner.rs"]
pub mod apprunner;
pub mod aws {
    pub use crate::apprunner;
}
#[path = "../../catalog-compute/src/apprunner/mod.rs"]
mod apprunner_config;
