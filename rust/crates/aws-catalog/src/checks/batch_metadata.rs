//! Stored Batch metadata only.
use super::{Check, Fault, Fields};
use crate::raw::Raw;

pub(super) const SERVICE_ENVIRONMENT: Check = Check {
    sites: &[
        "batch.CreateServiceEnvironment.check",
        "batch.UpdateServiceEnvironment.check",
    ],
    code: Some("ClientException"),
    run: |v| name(v, "serviceEnvironmentName"),
};

pub(super) const SCHEDULING_POLICY: Check = Check {
    sites: &[
        "batch.CreateSchedulingPolicy.check",
        "batch.UpdateSchedulingPolicy.check",
    ],
    code: Some("ClientException"),
    run: scheduling_policy,
};

pub(super) const CONSUMABLE_RESOURCE: Check = Check {
    sites: &["batch.CreateConsumableResource.check"],
    code: Some("ClientException"),
    run: consumable_resource,
};

fn name(input: &Fields, member: &str) -> Result<(), Fault> {
    if let Some(Raw::String(name)) = input.get(member)
        && (name.is_empty()
            || name.len() > 128
            || !name
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_'))
    {
        return Err(Fault::invalid(format!(
            "{member} must be 1 to 128 letters, digits, hyphens or underscores."
        )));
    }
    Ok(())
}

fn integer(value: Option<&Raw>) -> Option<i64> {
    match value {
        Some(Raw::Number(value)) => value.parse().ok(),
        _ => None,
    }
}

fn range(input: &Fields, member: &str, low: i64, high: i64) -> Result<(), Fault> {
    if integer(input.get(member)).is_some_and(|n| n < low || n > high) {
        return Err(Fault::invalid(format!(
            "{member} must be from {low} to {high}."
        )));
    }
    Ok(())
}

fn scheduling_policy(input: &mut Fields) -> Result<(), Fault> {
    name(input, "name")?;
    if let Some(Raw::Object(policy)) = input.get("fairsharePolicy") {
        range(policy, "shareDecaySeconds", 0, 604800)?;
        range(policy, "computeReservation", 0, 99)?;
    }
    Ok(())
}

fn consumable_resource(input: &mut Fields) -> Result<(), Fault> {
    name(input, "consumableResourceName")?;
    if let Some(Raw::String(kind)) = input.get("resourceType")
        && !matches!(kind.as_str(), "REPLENISHABLE" | "NON_REPLENISHABLE")
    {
        return Err(Fault::invalid(
            "resourceType must be REPLENISHABLE or NON_REPLENISHABLE.",
        ));
    }
    let total = integer(input.get("totalQuantity")).unwrap_or_default();
    if total < 0 {
        return Err(Fault::invalid("totalQuantity must be non-negative."));
    }
    input.insert("availableQuantity".into(), Raw::Number(total.to_string()));
    Ok(())
}

#[cfg(all(test, any(feature = "all-services", feature = "service-batch")))]
#[test]
fn metadata_hooks_register_without_job_execution() {
    let service = crate::load("batch").unwrap().with_service_checks();
    for name in [
        "CreateServiceEnvironment",
        "UpdateServiceEnvironment",
        "CreateSchedulingPolicy",
        "UpdateSchedulingPolicy",
        "CreateConsumableResource",
    ] {
        assert!(crate::table::supported(&service, name), "{name}");
    }
    assert!(!crate::table::supported(&service, "SubmitJob"));
}
