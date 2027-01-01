//! Amazon Keyspaces: keyspaces, tables and user-defined types as stored
//! configuration, with the checks and quotas of the service.
mod checks;
mod control;
pub mod cql;
mod names;
mod uses;

use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, fault, text},
    authorize::Checks,
    generate::Environment,
    value::Failure,
};

const SERVICE: &str = "keyspaces";

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "keyspaces.Resources.table.checkCreate",
        Hook::Stored(uses::new_table),
    ),
    (
        "keyspaces.Resources.type.checkCreate",
        Hook::Stored(uses::new_type),
    ),
    (
        "keyspaces.CreateKeyspace.check",
        Hook::Check(checks::create_keyspace),
    ),
    (
        "keyspaces.GetKeyspace.authorizeResource",
        Hook::Target(|checks, _| metadata(checks, "keyspaces")),
    ),
    (
        "keyspaces.ListKeyspaces.authorizeResource",
        Hook::Target(|checks, _| metadata(checks, "keyspaces")),
    ),
    (
        "keyspaces.CreateTable.check",
        Hook::Check(checks::create_table),
    ),
    (
        "keyspaces.GetTable.handle",
        Hook::Handle(control::get_table),
    ),
    (
        "keyspaces.ListTables.authorizeResource",
        Hook::Target(|checks, _| metadata(checks, "tables")),
    ),
    (
        "keyspaces.UpdateTable.check",
        Hook::Check(checks::update_table),
    ),
    (
        "keyspaces.UpdateTable.handle",
        Hook::Handle(control::update_table),
    ),
    (
        "keyspaces.CreateType.check",
        Hook::Check(checks::create_type),
    ),
    (
        "keyspaces.CreateType.authorizeResource",
        Hook::Target(owner),
    ),
    ("keyspaces.GetType.check", Hook::Check(checks::type_name)),
    ("keyspaces.GetType.handle", Hook::Handle(control::get_type)),
    (
        "keyspaces.ListTypes.authorizeResource",
        Hook::Target(|checks, _| metadata(checks, "types")),
    ),
    ("keyspaces.DeleteType.check", Hook::Check(checks::type_name)),
    (
        "keyspaces.DeleteType.authorizeResource",
        Hook::Target(owner),
    ),
    (
        "keyspaces.DeleteType.checkInUse",
        Hook::Stored(uses::unused_type),
    ),
    ("keyspaces.TagResource.check", Hook::Check(checks::tag)),
    ("keyspaces.TagResource.handle", Hook::Handle(control::tag)),
    (
        "keyspaces.UntagResource.check",
        Hook::Check(checks::taggable),
    ),
    (
        "keyspaces.UntagResource.handle",
        Hook::Handle(control::untag),
    ),
    (
        "keyspaces.ListTagsForResource.check",
        Hook::Check(checks::taggable),
    ),
    (
        "keyspaces.ListTagsForResource.handle",
        Hook::Handle(control::list_tags),
    ),
];

fn quota(message: String) -> Failure {
    fault("limit", "ServiceQuotaExceededException", message)
}
fn invalid(message: impl Into<String>) -> Failure {
    fault("validation", "", message)
}
fn missing(what: String) -> Failure {
    fault(
        "notfound",
        "ResourceNotFoundException",
        format!("{what} does not exist."),
    )
}

fn keyspace_arn(region: &str, account: &str, keyspace: &str) -> String {
    format!("arn:aws:cassandra:{region}:{account}:/keyspace/{keyspace}/")
}
/// The system table with the metadata that a read returns.
fn system_arn(region: &str, account: &str, table: &str) -> String {
    format!(
        "{}table/{table}",
        keyspace_arn(region, account, "system_schema_mcs")
    )
}
fn system_table(env: &Environment<'_>, table: &str) -> String {
    system_arn(env.region, env.account, table)
}
fn table_arn(env: &Environment<'_>, keyspace: &str, table: &str) -> String {
    format!(
        "{}table/{table}",
        keyspace_arn(env.region, env.account, keyspace)
    )
}

fn metadata(checks: &Checks<'_>, table: &str) -> String {
    system_arn(checks.region(), checks.account(), table)
}
/// A user-defined type has no ARN, so its keyspace stands for it.
fn owner(checks: &Checks<'_>, _: &str) -> String {
    keyspace_arn(
        checks.region(),
        checks.account(),
        text(checks.input(), "keyspaceName"),
    )
}
