//! Local AppConfig profile metadata and environment state from stored timestamps.
use super::*;
use rusqlite::{OptionalExtension, Transaction, params};

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "appconfig.CreateConfigurationProfile.check",
        Hook::Check(profile_input),
    ),
    (
        "appconfig.UpdateConfigurationProfile.check",
        Hook::Check(profile_input),
    ),
    (
        "appconfig.DeleteConfigurationProfile",
        Hook::Handle(attach::generic),
    ),
    ("appconfig.GetEnvironment.handle", Hook::Handle(read)),
    ("appconfig.ListEnvironments.handle", Hook::Handle(read)),
    ("appconfig.DeleteEnvironment", Hook::Handle(attach::generic)),
    (
        "appconfig.DeleteDeploymentStrategy",
        Hook::Handle(attach::generic),
    ),
];

fn unsupported_profile() -> Failure {
    attach::fault(
        "unimplemented",
        "",
        "Only hosted freeform profile metadata is supported locally.",
    )
}

fn profile_input(input: &mut Fields) -> attach::Checked {
    if input.keys().any(|key| {
        !matches!(
            key.as_str(),
            "ApplicationId"
                | "ConfigurationProfileId"
                | "Name"
                | "Description"
                | "LocationUri"
                | "Type"
                | "Tags"
        )
    }) || input.contains_key("LocationUri") && text(input, "LocationUri") != "hosted"
        || input.contains_key("Type") && text(input, "Type") != "AWS.Freeform"
    {
        return Err(unsupported_profile());
    }
    Ok(())
}

// A previously stored profile may have settings outside the local subset.
pub(crate) fn local_profile(row: &store::Row) -> attach::Checked {
    let doc = &row.document;
    if text(doc, "LocationUri") != "hosted"
        || doc.contains_key("Type") && text(doc, "Type") != "AWS.Freeform"
        || [
            "Validators",
            "KmsKeyIdentifier",
            "KmsKeyArn",
            "RetrievalRoleArn",
        ]
        .iter()
        .any(|key| doc.contains_key(*key))
    {
        return Err(unsupported_profile());
    }
    Ok(())
}

fn prefix(q: &Lookup) -> String {
    format!(
        "arn:aws:appconfig:{}:{}:application/",
        q.call.region, q.env.account
    )
}

fn read(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let mut reply = attach::generic(q, input, out)?;
    let prefix = prefix(q);
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let mut query = q.db.prepare(
        "SELECT CASE WHEN stop='rolledBack' THEN 'ROLLED_BACK'
                WHEN stop='reverted' THEN 'REVERTED'
                WHEN started_ms+(duration+bake)*60000>?2 THEN 'DEPLOYING'
                ELSE 'READY_FOR_DEPLOYMENT' END
         FROM aws_appconfig_deployments WHERE environment=?1 ORDER BY number DESC LIMIT 1",
    )?;
    let mut patch = |item: &mut Fields| -> Result<()> {
        let arn = format!(
            "{prefix}{}/environment/{}",
            text(item, "ApplicationId"),
            text(item, "Id")
        );
        if let Some(state) = query
            .query_row(params![arn, now], |row| row.get::<_, String>(0))
            .optional()?
        {
            item.insert("State".into(), Raw::String(state));
        }
        Ok(())
    };
    if let Some(Raw::Array(items)) = reply.get_mut("Items") {
        for item in items {
            if let Raw::Object(item) = item {
                patch(item)?;
            }
        }
    } else {
        patch(&mut reply)?;
    }
    Ok(reply)
}

// Run inside the ordinary delete transaction, after the lookup and before removal.
pub(crate) fn require_idle(tx: &Transaction<'_>, q: &Lookup, row: &store::Row) -> Result<()> {
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let active: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_appconfig_deployments
          WHERE stop IS NULL AND started_ms+(duration+bake)*60000>?1
            AND ((?2='environment' AND environment=?3)
              OR (?2='deploymentStrategy' AND environment LIKE ?4 AND strategy_id=?5)
              OR (?2='configurationProfile' AND instr(environment, ?6)=1 AND profile_id=?5)))",
        params![
            now,
            row.kind,
            row.arn,
            format!("{}%", prefix(q)),
            row.id,
            format!("{}{}/environment/", prefix(q), row.parent)
        ],
        |r| r.get(0),
    )?;
    if active {
        return Err(attach::fault(
            "conflict",
            "ConflictException",
            format!(
                "The {} is used by a deployment in progress; stop the deployment first.",
                row.kind
            ),
        )
        .into());
    }
    // Deleting a profile would also cascade into any stored version bodies.
    if row.kind == "configurationProfile"
        && tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_appconfig_versions WHERE profile=?1)",
            [&row.arn],
            |r| r.get::<_, bool>(0),
        )?
    {
        return Err(attach::fault(
            "unimplemented",
            "",
            "Deleting profiles with hosted versions is not supported locally.",
        )
        .into());
    }
    Ok(())
}
