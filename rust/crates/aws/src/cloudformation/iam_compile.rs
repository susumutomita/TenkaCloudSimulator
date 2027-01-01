//! CloudFormation compilation for the native IAM objects. Role validation
//! waits until every active profile has supplied its exact target name.
use super::{
    Error, Result,
    records::{Record, Resource},
};
use crate::{parameters::wire::encode, sdk::digest_text};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_core::policy::{ADMINISTRATOR, Policy};
use tenka_sim_rules::roles as iam;

mod role;
#[cfg(test)]
mod tests;

const NAMED: &str = "CAPABILITY_NAMED_IAM";
const PROFILE: &str = "AWS::IAM::InstanceProfile";
const ROLE: &str = "AWS::IAM::Role";
const POLICY: &str = "AWS::IAM::ManagedPolicy";

fn text(value: &Value) -> &str {
    value.as_str().unwrap_or_default()
}

fn generated(record: &Record, key: &str, max: usize) -> String {
    let base = format!("{}-{key}", record.name);
    let hash = digest_text(format!("{}\0{key}", record.id).as_bytes());
    // Stack and logical identifiers have already passed their ASCII checks.
    let stem = base.get(..max - 17).unwrap_or(&base);
    format!("{stem}-{}", &hash[..16])
}

fn role_name(record: &Record, key: &str, p: &Value) -> String {
    let explicit = text(&p["RoleName"]);
    if explicit.is_empty() {
        generated(record, key, 64)
    } else {
        explicit.to_owned()
    }
}

fn keys(props: &Value) -> impl Iterator<Item = &str> {
    props
        .as_object()
        .into_iter()
        .flat_map(|m| m.keys().map(String::as_str))
}

fn root_path(props: &Value) -> Result<()> {
    if props.get("Path").is_some_and(|p| p != "/") {
        return Err(Error::validation(
            "Only root-path native IAM resources are supported.",
        ));
    }
    Ok(())
}

fn native_name(
    record: &Record,
    key: &str,
    field: &str,
    capability: &str,
    p: &Value,
    max: usize,
) -> Result<String> {
    let Some(value) = p.get(field) else {
        return Ok(generated(record, key, max));
    };
    let name = text(value);
    if name.is_empty() {
        return Err(Error::validation(format!(
            "{field} must be a nonempty string."
        )));
    }
    if capability != NAMED {
        return Err(Error::validation(
            "Explicit IAM names require CAPABILITY_NAMED_IAM.",
        ));
    }
    Ok(name.into())
}

fn managed(record: &Record, key: &str, capability: &str, p: &Value) -> Result<String> {
    for k in keys(p) {
        match k {
            "ManagedPolicyName" | "Description" => {
                if !p[k].is_string() || k == "ManagedPolicyName" && text(&p[k]).is_empty() {
                    return Err(Error::validation(format!("{k} must be a string.")));
                }
            }
            "Path" => root_path(p)?,
            "PolicyDocument" => {}
            _ => {
                return Err(Error::validation(format!(
                    "Unsupported managed policy property: {k}"
                )));
            }
        }
    }
    let name = native_name(record, key, "ManagedPolicyName", capability, p, 128)?;
    if !iam::inline_name(&name) || !iam::managed_text(text(&p["Description"]), 1000) {
        return Err(Error::validation(
            "Use a valid customer policy name and description.",
        ));
    }
    let document = encode(&p["PolicyDocument"]);
    if !iam::managed_document(&document) {
        return Err(Error::validation(
            "Use a Latin-1 IAM JSON document of at most32KiB and6144 compact characters.",
        ));
    }
    Policy::parse(document.as_bytes())
        .map_err(|_| Error::validation("Use the supported identity-policy grammar."))?;
    Ok(iam::boundary_arn(&name))
}

fn native(
    record: &Record,
    key: &str,
    kind: &str,
    capability: &str,
    p: &Value,
) -> Result<(String, Value)> {
    if !matches!(capability, "CAPABILITY_IAM" | NAMED) {
        return Err(Error::validation(
            "Acknowledge CAPABILITY_IAM for native IAM resources.",
        ));
    }
    let mut state = json!({"Generation":""});
    if kind == POLICY {
        return Ok((managed(record, key, capability, p)?, state));
    }
    let profile = kind == PROFILE;
    for k in keys(p) {
        let allowed = if profile {
            matches!(k, "InstanceProfileName" | "Path" | "Roles")
        } else {
            matches!(
                k,
                "RoleName"
                    | "AssumeRolePolicyDocument"
                    | "Policies"
                    | "MaxSessionDuration"
                    | "Description"
                    | "Path"
                    | "ManagedPolicyArns"
                    | "Tags"
            )
        };
        if !allowed {
            return Err(Error::validation(format!(
                "Unsupported native IAM property: {k}"
            )));
        }
    }
    root_path(p)?;
    if profile {
        let name = native_name(record, key, "InstanceProfileName", capability, p, 128)?;
        if !iam::inline_name(&name) {
            return Err(Error::validation("Invalid native instance profile name."));
        }
        let list = p["Roles"]
            .as_array()
            .filter(|v| v.len() <= 1)
            .ok_or_else(|| {
                Error::validation("Roles must be an array with zero or one native role name.")
            })?;
        if let Some(role) = list.first() {
            if !iam::role_name(text(role)) {
                return Err(Error::validation("Use a native role name in Roles."));
            }
            state["RoleName"] = role.clone();
        }
        Ok((name, state))
    } else {
        let name = native_name(record, key, "RoleName", capability, p, 64)?;
        role::validate(&name, p)?;
        Ok((name, state))
    }
}

pub(super) fn resource(
    record: &Record,
    key: &str,
    kind: &str,
    capability: &str,
    props: &Value,
) -> Result<(String, Option<Value>)> {
    match kind {
        ROLE => Ok((role_name(record, key, props), None)),
        POLICY | PROFILE => {
            native(record, key, kind, capability, props).map(|(name, state)| (name, Some(state)))
        }
        _ => Err(Error::validation("Unsupported stored stack resource type.")),
    }
}

pub(super) fn roles(record: &mut Record, declared: Vec<Resource>, capability: &str) -> Result<()> {
    let mut active = BTreeMap::new();
    let mut targets = BTreeMap::<String, Vec<String>>::new();
    for (i, r) in record.resources.iter().enumerate() {
        active.insert(r.logical_id.clone(), i);
        if r.kind == PROFILE
            && let Some(name) = r.native_iam.as_ref().and_then(|m| m["RoleName"].as_str())
        {
            targets
                .entry(name.to_lowercase())
                .or_default()
                .push(name.to_owned());
        }
    }
    for r in declared {
        let index = active.get(&r.logical_id).copied();
        let names = index.and_then(|_| targets.get(&r.physical_id.to_lowercase()));
        if names.is_some_and(|names| names.iter().any(|name| name != &r.physical_id)) {
            return Err(Error::validation(
                "Instance profiles require exact in-template role names",
            ));
        }
        // Even inactive roles must pass validation. Only active declarations
        // are saved, with the legacy document or a native generation marker.
        if names.is_some() || role::uses_native(&r.properties) {
            let (_, marker) = native(record, &r.logical_id, ROLE, capability, &r.properties)?;
            if let Some(i) = index {
                record.resources[i].native_iam = Some(marker);
            }
        } else {
            let encoded = role::legacy(&r.physical_id, capability, &r.properties)?;
            if let Some(i) = index {
                record.resources[i].properties["SimulatorPolicy"] = Value::String(encoded);
                record.resources[i].native_iam = None;
            }
        }
    }
    Ok(())
}
