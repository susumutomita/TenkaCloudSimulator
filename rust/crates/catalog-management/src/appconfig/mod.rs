//! Strategy metadata only. Do not replicate strategies to other services.
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, fault},
    dispatch::Fields,
    raw::Raw,
};

pub(super) const HOOKS: &[Attachment] = &[(
    "appconfig.CreateDeploymentStrategy.check",
    Hook::Check(check_replication),
)];

fn check_replication(input: &mut Fields) -> Checked {
    if matches!(input.get("ReplicateTo"), Some(Raw::String(value)) if value == "SSM_DOCUMENT") {
        return Err(fault(
            "validation",
            "BadRequestException",
            "Saving a deployment strategy to an SSM document is not supported by the simulator.",
        ));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn strategy_stays_local() {
        let mut input = Fields::from([("ReplicateTo".into(), Raw::String("NONE".into()))]);
        assert!(check_replication(&mut input).is_ok());
        input.insert("ReplicateTo".into(), Raw::String("SSM_DOCUMENT".into()));
        assert!(
            matches!(check_replication(&mut input), Err(err) if err.code.as_deref() == Some("BadRequestException"))
        );
    }
}
