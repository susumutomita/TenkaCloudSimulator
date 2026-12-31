//! Keep the service tests runnable while the registration list is integrated.
extern crate alloc;
use tenka_sim_rules::policy;
#[path = "../src/codecatalyst/store.rs"]
mod projects;
#[path = "../../rules/src/aws/codecatalyst/mod.rs"]
mod rules;
#[path = "../src/codecatalyst/tests.rs"]
mod tests;
