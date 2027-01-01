//! AWS catalog: ml.
pub use tenka_sim_aws_catalog::sector::ML as SECTOR;

mod forecast;
pub mod polly;

use tenka_sim_aws_catalog::attach::Attachment;

/// The functions of a service of this crate, for the sites of its declaration.
pub fn hooks(model: &str) -> &'static [Attachment] {
    match model {
        "forecast" => forecast::serve::HOOKS,
        "forecastquery" => forecast::serve::QUERY,
        "polly" => polly::serve::HOOKS,
        _ => &[],
    }
}
