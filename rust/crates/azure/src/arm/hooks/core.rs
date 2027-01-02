//! Key Vault.
use super::{Change, Check};
use crate::arm::{
    Result, fail, refuse,
    value::{assign, between, flag, items, lookup, present, remove, same, text, whole},
};
use serde_json::Value;
use tenka_sim_rules::{azure::TENANT, policy::lower};

pub(super) fn rule(name: &str) -> Option<Check> {
    (name == "vaults").then_some(vault as Check)
}

pub(super) fn vault_name(name: &str) -> Result<()> {
    if !(3..=24).contains(&name.len()) {
        return Err(fail(
            400,
            "VaultNameNotValid",
            format!("The vault name '{name}' must be 3-24 characters."),
        ));
    }
    Ok(())
}

fn vault(c: &mut Change<'_>) -> Result<()> {
    let tenant = c.text("properties.tenantId");
    if !tenant.is_empty() && !same(tenant, TENANT) {
        return Err(refuse(format!(
            "Member 'properties.tenantId' must be the simulator tenant {TENANT}."
        )));
    }
    if items(c.document, "properties.accessPolicies")
        .iter()
        .any(|policy| !same(text(policy, "tenantId"), TENANT))
    {
        return Err(refuse(format!(
            "Access policy tenantId must be the simulator tenant {TENANT}."
        )));
    }
    if same(c.text("properties.createMode"), "recover") {
        return Err(refuse(
            "createMode 'recover' is not supported: the simulator does not retain deleted vaults.",
        ));
    }
    between(c.document, DAYS, 7, 90)?;
    let uri = format!("https://{}.vault.azure.net/", lower(c.name));
    assign(c.document, "properties.vaultUri", uri);
    protection(c)
}

const SOFT: &str = "properties.enableSoftDelete";
const PURGE: &str = "properties.enablePurgeProtection";
const DAYS: &str = "properties.softDeleteRetentionInDays";

/// Keep the settings that protect deleted secrets and keys. As Azure
/// documents, soft delete and purge protection cannot be turned off again, and
/// the retention period is chosen at creation. An update that leaves one of
/// them out does not change it.
fn protection(c: &mut Change<'_>) -> Result<()> {
    for setting in [SOFT, PURGE, DAYS] {
        if let Some(before) = lookup(c.previous, setting)
            && !present(c.document, setting)
        {
            assign(c.document, setting, before.clone());
        }
    }
    // An earlier version stored these settings without a meaning. Purge
    // protection that is false there says nothing, and the one that is true
    // needs soft delete.
    if !present(c.request, PURGE) && flag(c.document, PURGE, false) {
        remove(c.document, PURGE);
    }
    if flag(c.previous, SOFT, false) && flag(c.previous, PURGE, true) {
        assign(c.document, SOFT, true);
    }
    let period = |document: &Value| whole(document, DAYS).unwrap_or(90);
    let refusal = if flag(c.document, PURGE, false) {
        format!("Member '{PURGE}' does not accept false.")
    } else if flag(c.document, SOFT, false) && !c.creating() && !flag(c.previous, SOFT, false) {
        "Soft delete cannot be disabled once it is enabled.".into()
    } else if flag(c.document, SOFT, false) && flag(c.document, PURGE, true) {
        "Purge protection needs soft delete.".into()
    } else if !c.creating() && period(c.document) != period(c.previous) {
        format!("Member '{DAYS}' can be set only when the vault is created.")
    } else {
        return Ok(());
    };
    Err(refuse(refusal))
}
