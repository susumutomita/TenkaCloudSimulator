//! What an account sets for its audits. Only the checks that the simulator can
//! evaluate can be enabled.
use super::super::refuse;
use super::checks::{CHECKS, Rule, check};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook},
    authorize::Checks,
    dispatch::Fields,
    raw::Raw,
};

pub(in crate::iot) const HOOKS: &[Attachment] = &[
    (
        "iot.DescribeAccountAuditConfiguration.authorizeResource",
        Hook::Target(any),
    ),
    (
        "iot.UpdateAccountAuditConfiguration.authorizeResource",
        Hook::Target(any),
    ),
    (
        "iot.DeleteAccountAuditConfiguration.authorizeResource",
        Hook::Target(any),
    ),
    (
        "iot.UpdateAccountAuditConfiguration.check",
        Hook::Check(settings),
    ),
    (
        "iot.UpdateAccountAuditConfiguration.patch",
        Hook::Patch(merge),
    ),
];

/// The service authorization reference lists no resource type here.
fn any(_: &Checks<'_>, _: &str) -> String {
    "*".into()
}

/// A threshold is a whole number of days in the documented range.
fn days(value: &Raw) -> bool {
    matches!(value, Raw::String(text) if text.parse::<i64>().is_ok_and(|days| (30..=3652).contains(&days)))
}

fn settings(input: &mut Fields) -> Checked {
    if input.contains_key("auditNotificationTargetConfigurations") {
        return Err(refuse(
            "auditNotificationTargetConfigurations is not supported by the simulator: no audit notification is published.",
        ));
    }
    let Some(Raw::Object(sent)) = input.get("auditCheckConfigurations") else {
        return Ok(());
    };
    for (name, setting) in sent {
        let check = check(name).ok_or_else(|| {
            refuse(format!(
                "{name} is not an AWS IoT Device Defender audit check."
            ))
        })?;
        let Raw::Object(setting) = setting else {
            continue;
        };
        if setting.get("enabled") == Some(&Raw::Bool(true))
            && let Rule::Refused(reason) = check.rule
        {
            return Err(refuse(format!(
                "The simulator cannot evaluate {name}: {reason}."
            )));
        }
        let Some(Raw::Object(thresholds)) = setting.get("configuration") else {
            continue;
        };
        for (key, value) in thresholds {
            if key != check.threshold || !days(value) {
                let value = match value {
                    Raw::String(text) => text.as_str(),
                    _ => "",
                };
                return Err(refuse(format!(
                    "{name} takes no {key} of {value}; a threshold is a whole number of days from 30 to 3652."
                )));
            }
        }
    }
    Ok(())
}

/// Keep the checks, and the members of a check, that an update did not send.
fn merge(before: &Fields, document: &mut Fields) -> Checked {
    let object = |value: Option<&Raw>| match value {
        Some(Raw::Object(members)) => members.clone(),
        _ => Fields::new(),
    };
    let mut merged = CHECKS
        .iter()
        .map(|check| {
            let setting = Fields::from([("enabled".to_owned(), Raw::Bool(false))]);
            (check.name.to_owned(), Raw::Object(setting))
        })
        .collect::<Fields>();
    merged.extend(object(before.get("auditCheckConfigurations")));
    let mut enabled = false;
    for (name, value) in object(document.get("auditCheckConfigurations")) {
        let mut check = object(merged.get(&name));
        check.extend(object(Some(&value)));
        enabled |= check.get("enabled") == Some(&Raw::Bool(true));
        merged.insert(name, Raw::Object(check));
    }
    let absent = |document: &Fields| matches!(document.get("roleArn"), None | Some(Raw::Null));
    if absent(before) && (absent(document) || !enabled) {
        return Err(refuse(
            "The first UpdateAccountAuditConfiguration must send roleArn and enable at least one check.",
        ));
    }
    document.insert("auditCheckConfigurations".into(), Raw::Object(merged));
    Ok(())
}
