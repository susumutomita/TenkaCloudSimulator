//! Local CodeDeploy application names and custom Server configurations.
use super::*;
use rusqlite::{Transaction, params};
use std::collections::BTreeSet;

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "codedeploy.CreateApplication.check",
        Hook::Check(application),
    ),
    (
        "codedeploy.CreateDeploymentConfig.check",
        Hook::Check(create),
    ),
    ("codedeploy.GetDeploymentConfig", Hook::Handle(get)),
    (
        "codedeploy.DeleteDeploymentConfig.check",
        Hook::Check(|v| custom(v, "InvalidOperationException")),
    ),
    (
        "codedeploy.DeleteDeploymentConfig.checkInUse",
        Hook::Stored(unused),
    ),
    (
        "codedeploy.TagResource.check",
        Hook::Check(|v| tags(v.get("Tags"))),
    ),
];

fn invalid(code: &str, message: &str) -> Failure {
    attach::fault("validation", code, message)
}

fn tags(value: Option<&Raw>) -> attach::Checked {
    let Some(Raw::Array(items)) = value else {
        return Ok(());
    };
    if items.len() > 50 {
        return Err(invalid(
            "InvalidTagsToAddException",
            "The simulator stores at most 50 tags per resource.",
        ));
    }
    let mut seen = BTreeSet::new();
    for item in items {
        let Raw::Object(tag) = item else {
            return Err(attach::internal());
        };
        let key = text(tag, "Key");
        if key.is_empty()
            || key.chars().count() > 128
            || text(tag, "Value").chars().count() > 256
            || !seen.insert(key)
        {
            return Err(invalid(
                "InvalidTagsToAddException",
                "Each tag needs a distinct key of 1 to 128 characters and a value of at most 256 characters.",
            ));
        }
    }
    Ok(())
}

pub(crate) fn server(v: &Fields) -> attach::Checked {
    if !matches!(text(v, "computePlatform"), "" | "Server")
        || v.contains_key("zonalConfig")
        || v.contains_key("trafficRoutingConfig")
    {
        return Err(attach::fault(
            "unimplemented",
            "",
            "Only local Server definitions without traffic or zonal settings are supported.",
        ));
    }
    Ok(())
}

fn application(v: &mut Fields) -> attach::Checked {
    tags(v.get("tags"))?;
    server(v)
}

fn custom(v: &Fields, code: &str) -> attach::Checked {
    if text(v, "deploymentConfigName").starts_with("CodeDeployDefault.") {
        return Err(invalid(
            code,
            "CodeDeployDefault configurations are predefined by AWS and are not modeled by the simulator.",
        ));
    }
    Ok(())
}

fn create(v: &mut Fields) -> attach::Checked {
    custom(v, "InvalidDeploymentConfigNameException")?;
    if matches!(text(v, "computePlatform"), "" | "Server") {
        if !v.contains_key("minimumHealthyHosts") {
            return Err(invalid(
                "InvalidMinimumHealthyHostValueException",
                "Server deployment configurations require minimumHealthyHosts.",
            ));
        }
        if v.contains_key("trafficRoutingConfig") {
            return Err(invalid(
                "InvalidTrafficRoutingConfigurationException",
                "Traffic routing applies only to Lambda and ECS deployment configurations.",
            ));
        }
    }
    server(v)
}

fn get(q: &mut Lookup, _: &Input, out: &mut Projection) -> Result<Fields> {
    custom(q.input, "InvalidDeploymentConfigNameException")?;
    attach::only(q, &[])?;
    let (row, _) = q.lookup(attach::resource(q, "deploymentConfig")?)?;
    server(&row.document)?;
    Ok(out.output(&row)?)
}

fn unused(_: &mut Lookup, tx: &Transaction, row: &mut store::Row) -> Result<()> {
    server(&row.document)?;
    let users: i64 = tx.query_row(
        "SELECT count(*) FROM aws_catalog_resources
         WHERE service='codedeploy' AND region=? AND kind='deploymentGroup'
         AND json_extract(document,'$.deploymentConfigName')=?",
        params![row.region, row.name],
        |r| r.get(0),
    )?;
    if users != 0 {
        return Err(attach::fault(
            "dependents",
            "DeploymentConfigInUseException",
            format!(
                "The deployment configuration {} is still used by {users} deployment group(s).",
                row.name
            ),
        )
        .into());
    }
    Ok(())
}
