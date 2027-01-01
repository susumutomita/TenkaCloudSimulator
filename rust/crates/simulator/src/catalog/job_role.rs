//! The access that the role of a job gives a service. It is the access of the
//! role, not that of the caller who started the job.
use super::{catalog::attach::Allows, internal};
use crate::policy::{Decision, Policy};
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_aws::roles;
use tenka_sim_aws_catalog::{handover::quote, raw::Fault, value::Failure};
use tenka_sim_rules::roles::{PREFIX, role_name};

fn deny<T>(message: String) -> Result<T, Failure> {
    Err(Fault::invalid(message).into())
}

pub fn access(
    tx: &Transaction<'_>,
    service: &str,
    role: &str,
    region: &str,
    bucket: &str,
) -> Result<Allows, Failure> {
    let Some(name) = role.strip_prefix(PREFIX).filter(|name| role_name(name)) else {
        return deny(format!(
            "The role {} is not a role of this simulator account.",
            quote(role)
        ));
    };
    match roles::get(tx, name) {
        Ok(_) => {}
        Err(error) if error.code == "NoSuchEntity" => {
            return deny(format!("The role {name} does not exist."));
        }
        Err(_) => return Err(internal()),
    }
    let Some(stored) = roles::trusted_by(tx, role, service).map_err(|_| internal())? else {
        return deny(format!("The role {name} does not trust {service}."));
    };
    let one = |sql: &str, key: &str| {
        tx.query_row(sql, [key], |row| row.get::<_, String>(0))
            .optional()
            .map_err(|_| internal())
    };
    if one("SELECT region FROM buckets WHERE name=?", bucket)?.as_deref() != Some(region) {
        return deny(format!("Bucket {bucket} does not exist in {region}."));
    }
    let Some(policy) = one(
        "SELECT document FROM identity_policies WHERE name=?",
        &stored,
    )?
    else {
        return deny(format!(
            "The role {name} has no policy that allows S3 access."
        ));
    };
    let Ok(policy) = Policy::parse_role(policy.as_bytes()) else {
        return deny(format!("The policy of role {name} cannot be evaluated."));
    };
    Ok(Box::new(move |action, resource| {
        policy.evaluate(action, resource) == Decision::Allowed
    }))
}
