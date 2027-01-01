//! AWS catalog: management.
pub use tenka_sim_aws_catalog::sector::MANAGEMENT as SECTOR;

mod appconfig;
pub mod budgets;
pub mod ce;
pub mod config;
mod cur;
pub mod health;
mod rbin;
pub mod servicecatalog;
pub mod ssm_incidents;
pub mod wellarchitected;

use tenka_sim_aws_catalog::attach::Attachment;

/// The functions of a service of this crate, for the sites of its declaration.
pub fn hooks(model: &str) -> &'static [Attachment] {
    match model {
        "appconfig" => appconfig::HOOKS,
        "budgets" => budgets::serve::HOOKS,
        "ce" => ce::serve::HOOKS,
        "config" => config::serve::HOOKS,
        "cur" => cur::HOOKS,
        "health" => health::serve::HOOKS,
        "rbin" => rbin::HOOKS,
        "servicecatalog" => servicecatalog::serve::HOOKS,
        "ssm-incidents" => ssm_incidents::serve::HOOKS,
        "wellarchitected" => wellarchitected::serve::HOOKS,
        _ => &[],
    }
}
