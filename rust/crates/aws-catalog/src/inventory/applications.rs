//! Elastic Beanstalk application and source-free version metadata only.
use super::*;
pub(crate) const HOOKS: &[Attachment] = &[
    (
        "elasticbeanstalk.Resources.application",
        Hook::View(templates),
    ),
    (
        "elasticbeanstalk.CreateApplication.check",
        Hook::Check(application),
    ),
    (
        "elasticbeanstalk.CreateApplicationVersion.check",
        Hook::Check(version),
    ),
    (
        "elasticbeanstalk.DescribeApplicationVersions.check",
        Hook::Check(versions),
    ),
    ("elasticbeanstalk.DeleteApplication", Hook::Handle(delete)),
    (
        "elasticbeanstalk.DeleteApplicationVersion",
        Hook::Handle(delete),
    ),
    ("elasticbeanstalk.ListTagsForResource", Hook::Handle(tags)),
];
fn unsupported() -> Failure {
    attach::fault(
        "unimplemented",
        "",
        "Only local application and source-free version metadata is supported.",
    )
}
fn invalid(s: impl Into<String>) -> Failure {
    crate::raw::Fault::invalid(s).into()
}
fn templates(v: &attach::Viewed, doc: &mut Fields) -> attach::Checked {
    let rows = store::read::list(
        v.db,
        "elasticbeanstalk",
        &v.row.region,
        "configurationTemplate",
        &v.row.id,
    )
    .map_err(|_| attach::internal())?;
    doc.insert(
        "ConfigurationTemplates".into(),
        Raw::Array(rows.into_iter().map(|r| Raw::String(r.name)).collect()),
    );
    Ok(())
}
fn name(input: &Fields, key: &str) -> attach::Checked {
    if text(input, key).contains('/') {
        return Err(invalid(format!("{key} must not contain a forward slash.")));
    }
    Ok(())
}
fn application(input: &mut Fields) -> attach::Checked {
    name(input, "ApplicationName")?;
    if input.contains_key("ResourceLifecycleConfig") {
        return Err(unsupported());
    }
    Ok(())
}
fn version(input: &mut Fields) -> attach::Checked {
    name(input, "VersionLabel")?;
    for key in [
        "SourceBundle",
        "SourceBuildInformation",
        "BuildConfiguration",
    ] {
        if input.contains_key(key) {
            return Err(invalid(format!(
                "{key} is not supported: the simulator never reads or builds a source."
            )));
        }
    }
    for key in ["Process", "AutoCreateApplication"] {
        if matches!(input.remove(key), Some(Raw::Bool(true))) {
            return Err(invalid(format!(
                "{key}=true is not supported by the simulator."
            )));
        }
    }
    Ok(())
}
fn versions(input: &mut Fields) -> attach::Checked {
    if !input.contains_key("ApplicationName") {
        return Err(invalid("ApplicationName is required by the simulator."));
    }
    Ok(())
}
fn tags(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let prefix = format!(
        "arn:aws:elasticbeanstalk:{}:{}:",
        q.call.region, q.env.account
    );
    if !text(q.input, "ResourceArn")
        .strip_prefix(&prefix)
        .is_some_and(|s| s.starts_with("application/") || s.starts_with("applicationversion/"))
    {
        return Err(unsupported().into());
    }
    attach::generic(q, input, out)
}
fn delete(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    if ["TerminateEnvByForce", "DeleteSourceBundle"]
        .iter()
        .any(|&k| matches!(q.input.get(k), Some(Raw::Bool(true))))
    {
        return Err(unsupported().into());
    }
    attach::generic(q, input, out)
}
// Check in the same transaction as the generic cascade. Do not infer the
// lifecycle of an environment or remove its templates, events or versions.
pub(crate) fn check_delete(tx: &rusqlite::Transaction, row: &store::Row) -> Result<()> {
    let app = if row.kind == "application" {
        &row.id
    } else {
        &row.parent
    };
    let children = store::write::count_children(
        tx,
        "elasticbeanstalk",
        &row.region,
        app,
        &["environment", "configurationTemplate"],
    )?;
    if children > 0
        || tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_eb_events WHERE region=? AND application=?)",
            [&row.region, app],
            |r| r.get::<_, bool>(0),
        )?
    {
        return Err(unsupported().into());
    }
    Ok(())
}
