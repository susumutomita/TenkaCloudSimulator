//! Configuration and lifecycle metadata only. The catalog caller owns the
//! operation-specific refusal checks, tag validation and storage transaction.
use tenka_sim_aws_catalog::{
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};
use tenka_sim_rules::aws::elasticache as rules;
pub mod config;
pub mod status;

fn text(value: Option<&Raw>) -> &str {
    match value {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}

fn string(value: &str) -> Raw {
    Raw::String(value.to_owned())
}

fn fault(kind: &str, code: &str, message: impl Into<String>) -> Failure {
    let mut failure = Failure::from(Fault {
        kind: kind.into(),
        message: message.into(),
    });
    failure.code = Some(code.into());
    failure
}
