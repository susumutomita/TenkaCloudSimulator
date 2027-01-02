//! AWS catalog: management.
pub use tenka_sim_aws_catalog::sector::MANAGEMENT as SECTOR;

mod appconfig;
mod archive;
mod artifact;
pub mod budgets;
pub mod ce;
pub mod config;
pub mod continuum;
mod cur;
mod devops_agent;
pub mod health;
mod paged;
mod rbin;
mod seal;
pub mod servicecatalog;
mod ssm_contacts;
mod ssm_incidents;
pub mod wellarchitected;

use tenka_sim_aws_catalog::{attach::Attachment, control::Sink};

/// The functions of a service of this crate, for the sites of its declaration.
pub fn hooks(model: &str) -> &'static [Attachment] {
    match model {
        "appconfig" => appconfig::HOOKS,
        "artifact" => artifact::HOOKS,
        "budgets" => budgets::serve::HOOKS,
        "ce" => ce::serve::HOOKS,
        "config" => config::serve::HOOKS,
        "continuum" => continuum::HOOKS,
        "cur" => cur::HOOKS,
        "devops-agent" => devops_agent::HOOKS,
        "health" => health::serve::HOOKS,
        "rbin" => rbin::HOOKS,
        "servicecatalog" => servicecatalog::serve::HOOKS,
        "ssm-contacts" => ssm_contacts::HOOKS,
        "ssm-incidents" => ssm_incidents::HOOKS,
        "wellarchitected" => wellarchitected::serve::HOOKS,
        _ => &[],
    }
}

/// What the services of this crate keep for the operator in place of sending.
pub const SINKS: &[Sink] = &[ssm_incidents::sink::SINK];
