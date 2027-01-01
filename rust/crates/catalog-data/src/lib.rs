//! AWS catalog: data.
pub use tenka_sim_aws_catalog::sector::DATA as SECTOR;

mod glacier;
mod keyspaces;
mod mq;
mod rds_data;
#[path = "redshift-data/mod.rs"]
pub mod redshift_data;

use tenka_sim_aws_catalog::attach::Attachment;

/// The functions of a service of this crate, for the sites of its declaration.
pub fn hooks(model: &str) -> &'static [Attachment] {
    match model {
        "glacier" => glacier::HOOKS,
        "keyspaces" => keyspaces::HOOKS,
        "mq" => mq::HOOKS,
        "redshift-data" => redshift_data::HOOKS,
        "rds-data" => rds_data::HOOKS,
        _ => &[],
    }
}
