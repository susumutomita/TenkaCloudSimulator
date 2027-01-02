//! AppConfig environment metadata, derived from existing timestamps only.
use super::*;
use rusqlite::{OptionalExtension, Transaction, params};

pub(crate) const HOOKS: &[Attachment] = &[
    ("appconfig.GetEnvironment.handle", Hook::Handle(read)),
    ("appconfig.ListEnvironments.handle", Hook::Handle(read)),
    ("appconfig.DeleteEnvironment", Hook::Handle(attach::generic)),
    (
        "appconfig.DeleteDeploymentStrategy",
        Hook::Handle(attach::generic),
    ),
];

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
              OR (?2='deploymentStrategy' AND environment LIKE ?4 AND strategy_id=?5)))",
        params![now, row.kind, row.arn, format!("{}%", prefix(q)), row.id],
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
    Ok(())
}
