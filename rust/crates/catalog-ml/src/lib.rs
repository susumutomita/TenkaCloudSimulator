//! AWS catalog: ml.
pub use tenka_sim_aws_catalog::sector::ML as SECTOR;

mod agentcore;
mod forecast;
mod healthlake;
mod lex;
mod personalize;
pub mod polly;

use tenka_sim_aws_catalog::{attach::Attachment, traffic::Traffic};

/// What the services of this crate serve outside their official models.
pub const TRAFFIC: &[Traffic] = &[healthlake::fhir::TRAFFIC];

/// The functions of a service of this crate, for the sites of its declaration.
pub fn hooks(model: &str) -> &'static [Attachment] {
    match model {
        "bedrock-agentcore" => agentcore::DATA,
        "bedrock-agentcore-control" => agentcore::HOOKS,
        "forecast" => forecast::serve::HOOKS,
        "forecastquery" => forecast::serve::QUERY,
        "healthlake" => healthlake::HOOKS,
        "lexv2-models" => lex::HOOKS,
        "personalize" => personalize::HOOKS,
        "personalize-runtime" => personalize::RUNTIME,
        "polly" => polly::serve::HOOKS,
        _ => &[],
    }
}
