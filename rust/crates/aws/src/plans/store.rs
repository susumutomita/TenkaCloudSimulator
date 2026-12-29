use super::{Failure, internal, invalid, plans};
use crate::{dynamodb, parameters::wire::encode};
use plans::{Instruction, Request, Source};
use rusqlite::{OptionalExtension, Transaction, params};
use tenka_sim_core::{Host, id::random_hex};
pub(super) struct Error(pub Failure);
pub(super) type Result<T> = std::result::Result<T, Error>;
impl From<Failure> for Error {
    fn from(e: Failure) -> Self {
        Self(e)
    }
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self(internal())
    }
}
impl From<serde_json::Error> for Error {
    fn from(_: serde_json::Error) -> Self {
        Self(internal())
    }
}
fn one(n: usize) -> Result<()> {
    if n == 1 {
        Ok(())
    } else {
        Err(Error(internal()))
    }
}
pub(super) fn key(source: &Source) -> String {
    if !source.stack.is_empty() {
        return format!("stack\0{}", source.stack);
    }
    let mut tags = source.tag_filters.clone();
    for t in &mut tags {
        t.values.sort()
    }
    tags.sort_by(|a, b| a.key.cmp(&b.key));
    format!("tags\0{}", encode(&tags))
}
fn unique(tx: &Transaction<'_>, region: &str, key: &str, except: &str) -> Result<()> {
    let owner: Option<String> = tx
        .query_row(
            "SELECT name FROM aws_autoscaling_plans WHERE region=? AND source_key=? AND name<>?",
            [region, key, except],
            |r| r.get(0),
        )
        .optional()?;
    if let Some(owner) = owner {
        return Err(invalid(format!("An application source can have only one scaling plan; scaling plan {owner} already uses it.")).into());
    }
    Ok(())
}

pub(super) fn write(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    op: &str,
    q: &Request,
) -> Result<String> {
    let name = q.name.as_str();
    let missing = || {
        Failure(
            "ObjectNotFoundException",
            format!("Scaling plan {name} does not exist."),
        )
    };
    if op == plans::DELETE {
        tx.execute(
            "DELETE FROM aws_autoscaling_plan_resources WHERE region=? AND plan=?",
            [region, name],
        )?;
        let n = tx.execute(
            "DELETE FROM aws_autoscaling_plans WHERE region=? AND name=?",
            [region, name],
        )?;
        if n == 0 {
            return Err(missing().into());
        }
        one(n)?;
        return Ok("{}".into());
    }
    let count = if op == plans::CREATE {
        tx.query_row("SELECT count(*) FROM aws_autoscaling_plans", [], |r| {
            r.get::<_, i64>(0)
        })?
    } else {
        0
    };
    let exists: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_autoscaling_plans WHERE region=? AND name=?)",
        [region, name],
        |r| r.get(0),
    )?;
    if op == plans::CREATE {
        if exists {
            return Err(invalid(format!("Scaling plan {name} already exists.")).into());
        }
        if count >= 100 {
            return Err(Failure(
                "LimitExceededException",
                "The simulator limit of 100 scaling plans per database is reached.".into(),
            )
            .into());
        }
        let source = q.source.as_ref().ok_or_else(internal)?;
        let key = key(source);
        unique(tx, region, &key, "")?;
        let generation = random_hex::<16>(host).map_err(|_| internal())?;
        let now = host.unix_millis();
        one(tx.execute(
            "INSERT INTO aws_autoscaling_plans VALUES(?,?,?,?,?,?,?)",
            params![region, name, key, encode(source), now, now, generation],
        )?)?;
    } else {
        if !exists {
            return Err(missing().into());
        }
        if let Some(source) = &q.source {
            let key = key(source);
            unique(tx, region, &key, name)?;
            one(tx.execute(
                "UPDATE aws_autoscaling_plans SET source_key=?,source=? WHERE region=? AND name=?",
                params![key, encode(source), region, name],
            )?)?;
        }
    }
    if let Some(items) = &q.instructions {
        apply(tx, region, name, items)?
    }
    if op == plans::CREATE {
        return Ok(r#"{"ScalingPlanVersion":1}"#.into());
    }
    if q.source.is_some() || q.instructions.is_some() {
        one(tx.execute(
            "UPDATE aws_autoscaling_plans SET status_start=? WHERE region=? AND name=?",
            params![host.unix_millis(), region, name],
        )?)?;
    }
    Ok("{}".into())
}

fn apply(tx: &Transaction<'_>, region: &str, plan: &str, items: &[Instruction]) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_autoscaling_plan_resources WHERE region=? AND plan=?",
        [region, plan],
    )?;
    for (ordinal, i) in items.iter().enumerate() {
        let resource = &i.resource_id;
        let dim = &i.scalable_dimension;
        let registered:i64=tx.query_row("SELECT count(*) FROM aws_app_scaling_targets WHERE region=? AND resource=? AND dimension=?",params![region,resource,dim],|r|r.get(0))?;
        if registered != 0 {
            return Err(invalid(
                "This dimension is already registered with Application Auto Scaling.",
            )
            .into());
        }
        let owner:Option<String>=tx.query_row("SELECT plan FROM aws_autoscaling_plan_resources WHERE region=? AND namespace=? AND resource_id=? AND dimension=?",params![region,i.service_namespace,resource,dim],|r|r.get(0)).optional()?;
        if let Some(owner) = owner {
            return Err(invalid(format!(
                "{resource} {dim} is already managed by scaling plan {owner}."
            ))
            .into());
        }
        let table = dynamodb::store::get(tx, region, i.table()).map_err(|e| {
            if e.0 == "ResourceNotFoundException" {
                invalid(format!(
                    "Scaling target {resource} was not found in {region}."
                ))
            } else {
                internal()
            }
        })?;
        if table.billing_mode != "PROVISIONED" {
            return Err(invalid(format!("Scaling target {resource} uses on-demand capacity; only PROVISIONED tables have capacity units to scale.")).into());
        }
        let (current, sql) = if dim == plans::WRITE {
            (
                table.write_units,
                "UPDATE aws_dynamodb_tables SET write_units=? WHERE region=? AND name=? AND table_id=?",
            )
        } else {
            (
                table.read_units,
                "UPDATE aws_dynamodb_tables SET read_units=? WHERE region=? AND name=? AND table_id=?",
            )
        };
        let bounded = current.clamp(i.min_capacity, i.max_capacity);
        if bounded != current {
            one(tx.execute(sql, params![bounded, region, i.table(), table.table_id])?)?
        }
        one(tx.execute(
            "INSERT INTO aws_autoscaling_plan_resources VALUES(?,?,?,?,?,?,?,?)",
            params![
                region,
                plan,
                ordinal as i64,
                i.service_namespace,
                resource,
                dim,
                super::describe::document(i)?,
                table.table_id
            ],
        )?)?;
    }
    Ok(())
}
