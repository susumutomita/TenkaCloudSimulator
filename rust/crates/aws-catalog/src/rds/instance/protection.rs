use super::*;
fn state(msg: impl Into<String>) -> references::Error {
    fail("conflict", "InvalidDBInstanceStateFault", msg).into()
}

pub fn stack_owned(r: &Row) -> Result<()> {
    if r.document.contains_key("SimulatorStack") {
        return Err(state(format!(
            "The DB instance {} belongs to a CloudFormation stack, whose virtual machine runs its engine. The simulator changes, stops, copies or deletes it only with the stack.",
            r.name
        )));
    }
    Ok(())
}
pub fn unprotected(r: &Row) -> Result<()> {
    if r.service == "rds" && enabled(&r.document, "DeletionProtection") {
        let kind = match r.kind.as_str() {
            "dbInstance" => "DB Instance",
            "dbCluster" => "Cluster",
            _ => "",
        };
        return Err(fail(
            "missing",
            "InvalidParameterCombination",
            format!(
                "Cannot delete protected {kind}, please disable deletion protection and try again."
            ),
        )
        .into());
    }
    Ok(())
}

pub(super) fn snapshottable(q: &Call<'_, '_, '_, '_>, r: &Row) -> Result<()> {
    stack_owned(r)?;
    if checks::cluster_instance(&r.document) {
        return Err(invalid(format!(
            "The DB instance {} belongs to a DB cluster, whose snapshots are DB cluster snapshots.",
            r.name
        ))
        .into());
    }
    if super::super::owns_private(q, r) {
        return Err(state(format!(
            "The DB instance {} runs the local PostgreSQL process, whose data the simulator cannot put into a snapshot.",
            r.name
        )));
    }
    Ok(())
}
fn final_guard(q: &mut Call<'_, '_, '_, '_>, r: &Row, member: &str) -> Result<()> {
    if let Some(Raw::String(name)) = q.input.get(member) {
        let target = arn(q, "dbSnapshot", name);
        for resource in [&r.arn, &target] {
            q.auth.action("rds:CreateDBSnapshot", resource)?;
        }
        snapshottable(q, r)?;
    }
    Ok(())
}
fn modify(q: &mut Call<'_, '_, '_, '_>, r: &Row) -> Result<()> {
    if enabled(q.input, "DeletionProtection") && checks::cluster_instance(&r.document) {
        return Err(checks::cluster_protection().into());
    }
    if let Some(Raw::String(name)) = q.input.get("NewDBInstanceIdentifier") {
        let target = arn(q, "dbInstance", name);
        q.auth.action("rds:ModifyDBInstance", &target)?;
        if name == &r.name {
            return Err(admit::exists(resource(q, "dbInstance"), name).into());
        }
        if super::super::owns_private(q, r) {
            return Err(state(format!(
                "The DB instance {} runs the local PostgreSQL process, which keeps its name.",
                r.name
            )));
        }
    }
    const ALLOWED: &[&str] = &[
        INSTANCE,
        "ApplyImmediately",
        "DBInstanceClass",
        "DBParameterGroups",
        "OptionGroupMemberships",
    ];
    if text(&r.document, "DBInstanceStatus") == "stopped"
        && q.input.keys().any(|k| !ALLOWED.contains(&k.as_str()))
    {
        return Err(state(format!(
            "The DB instance {} is stopped; until it is started only its instance class, option group and DB parameter group can be modified.",
            r.name
        )));
    }
    Ok(())
}

pub fn guard(q: &mut Call<'_, '_, '_, '_>, r: &Row) -> Result<()> {
    if q.call.name == "DeleteDBSnapshot" {
        return snapshot::available(r);
    }
    stack_owned(r)?;
    let id = &r.name;
    let d = &r.document;
    let stopped = text(d, "DBInstanceStatus") == "stopped";
    match q.call.name {
        "StopDBInstance" => {
            final_guard(q, r, SNAPSHOT)?;
            if checks::cluster_instance(d) {
                return Err(invalid(format!(
                    "The DB instance {id} belongs to a DB cluster, which is stopped as a whole."
                ))
                .into());
            }
            if stopped {
                return Err(state(format!("The DB instance {id} is already stopped.")));
            }
            if enabled(d, "MultiAZ") && text(d, "Engine").starts_with("sqlserver-") {
                return Err(state(format!(
                    "RDS for SQL Server does not stop the Multi-AZ DB instance {id}."
                )));
            }
        }
        "StartDBInstance" => {
            if checks::cluster_instance(d) {
                return Err(invalid(format!(
                    "The DB instance {id} belongs to a DB cluster, which is started as a whole."
                ))
                .into());
            }
            if !stopped {
                let status = sprint(d.get("DBInstanceStatus").unwrap_or(&Raw::Null));
                return Err(state(format!(
                    "The DB instance {id} is {status}; only a stopped DB instance can be started."
                )));
            }
        }
        "RebootDBInstance" => {
            let status = if clusters::aurora_tracked(d) {
                clusters::aurora_status(d, q.env.now)?
            } else {
                clusters::instance_status(q.db, r, q.env.now)?
            };
            if status != "available" {
                return Err(state(format!(
                    "The DB instance {id} is {status}; only an available DB instance can be rebooted."
                )));
            }
        }
        "ModifyDBInstance" => modify(q, r)?,
        "DeleteDBInstance" => {
            unprotected(r)?;
            final_guard(q, r, FINAL)?;
        }
        _ => return Err(store::Error::Invalid("unbound RDS instance guard").into()),
    }
    Ok(())
}
