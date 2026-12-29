//! Commit native resources, ownership and events together.
use super::{
    Error, Result, events, internal,
    query::{Form, get},
    records::{self, Record, Resource},
    s3,
};
use rusqlite::{Transaction, params};
use tenka_sim_core::{
    Host,
    policy::{Decision, Snapshot},
};
const BUCKET: &str = "AWS::S3::Bucket";
const PARAM: &str = "AWS::SSM::Parameter";
pub(super) fn authorize(policy: &Snapshot, action: &str, resource: &str) -> Result<()> {
    if policy.decision(action, resource) == Decision::Allowed {
        return Ok(());
    }
    Err(Error::denied(format!(
        "Identity policy does not allow {action} on {resource}."
    )))
}
pub(super) fn permissions(policy: &Snapshot, record: &Record, deleting: bool) -> Result<()> {
    for r in &record.resources {
        match r.kind.as_str() {
            BUCKET => {
                let arn = format!("arn:aws:s3:::{}", r.physical_id);
                for op in s3::actions(r, deleting) {
                    authorize(policy, op, &arn)?
                }
            }
            PARAM => authorize(
                policy,
                if deleting {
                    "ssm:DeleteParameter"
                } else {
                    "ssm:PutParameter"
                },
                &tenka_sim_rules::parameters::arn(&record.region, &r.physical_id),
            )?,
            _ => return Err(Error::validation("Unsupported stored stack resource type.")),
        }
    }
    Ok(())
}
fn namespace<'a>(stack: &'a Record, r: &Resource) -> &'a str {
    if r.kind == BUCKET { "" } else { &stack.region }
}
fn conflict(e: rusqlite::Error, message: &str) -> Error {
    if e.sqlite_error_code() == Some(rusqlite::ErrorCode::ConstraintViolation) {
        Error("AlreadyExistsException", message.into())
    } else {
        internal()
    }
}

pub(super) fn insert(tx: &Transaction<'_>, host: &dyn Host, stack: &Record) -> Result<()> {
    records::insert(tx, stack)?;
    events::begin(tx, stack)?;
    events::append(tx, host, stack, None, "CREATE_IN_PROGRESS", "")?;
    for r in &stack.resources {
        events::append(tx, host, stack, Some(r), "CREATE_IN_PROGRESS", "")?;
        let (sql, limit) = if r.kind == BUCKET {
            (
                "SELECT count(*) FROM buckets",
                tenka_sim_rules::store::MAX_BUCKETS,
            )
        } else {
            ("SELECT count(*) FROM aws_ssm_parameters", 1000)
        };
        if tx.query_row(sql, [], |r| r.get::<_, i64>(0))? >= limit as i64 {
            return Err(Error(
                "LimitExceededException",
                "Simulator resource limit reached.".into(),
            ));
        }
        tx.execute(
            "INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)",
            params![namespace(stack, r), r.kind, r.physical_id, stack.id],
        )
        .map_err(|e| {
            conflict(
                e,
                "Resource belongs to an existing stack, including drifted resources.",
            )
        })?;
        const REFUSAL: &str = "A resource already exists or its creation was rejected.";
        match r.kind.as_str() {
            PARAM => {
                let field = |key: &str| {
                    r.properties
                        .get(key)
                        .and_then(|v| v.as_str())
                        .unwrap_or_default()
                };
                tx.execute(
                    "INSERT INTO aws_ssm_parameters VALUES(?,?,?,?,?,?,?)",
                    params![
                        stack.region,
                        r.physical_id,
                        field("Type"),
                        field("Value"),
                        field("Description"),
                        1,
                        host.unix_millis() as f64 / 1000.0
                    ],
                )
                .map_err(|e| conflict(e, REFUSAL))?;
            }
            BUCKET => s3::create(tx, host, stack, r).map_err(|e| {
                if e.0 == "InternalFailure" {
                    e
                } else {
                    Error("AlreadyExistsException", REFUSAL.into())
                }
            })?,
            _ => return Err(internal()),
        }
        events::append(tx, host, stack, Some(r), "CREATE_COMPLETE", "")?;
    }
    events::finish(tx, host, stack, false)
}

pub(super) fn delete(
    tx: &Transaction<'_>,
    host: &dyn Host,
    policy: &Snapshot,
    region: &str,
    form: &Form,
) -> Result<String> {
    let token = get(form, "ClientRequestToken");
    let name = get(form, "StackName");
    if name.is_empty() {
        return Err(Error::validation("Specify a stack name or ID."));
    }
    let captured = records::load(tx, region, name);
    if let Some(previous) = events::replay(tx, region, name, token)? {
        authorize(policy, "cloudformation:DeleteStack", &previous.id)?;
        return Ok(String::new());
    }
    let stacks = captured?;
    let [stack] = stacks.as_slice() else {
        return Err(Error::validation("Specify exactly one stack."));
    };
    authorize(policy, "cloudformation:DeleteStack", &stack.id)?;
    permissions(policy, stack, true)?;
    if form.keys().any(|k| k.starts_with("RetainResources.")) {
        return Err(Error::validation(
            "RetainResources requires a stack in the DELETE_FAILED state.",
        ));
    }
    events::begin(tx, stack)?;
    events::save_token(tx, stack, token)?;
    events::append(tx, host, stack, None, "DELETE_IN_PROGRESS", "")?;
    for r in stack.resources.iter().rev() {
        events::append(tx, host, stack, Some(r), "DELETE_IN_PROGRESS", "")?;
        let owned:i64=tx.query_row("SELECT count(*) FROM aws_cfn_ownership WHERE namespace=? AND kind=? AND physical_id=? AND stack_id=?",params![namespace(stack,r),r.kind,r.physical_id,stack.id],|r|r.get(0))?;
        if owned != 1 {
            return Err(Error::validation(
                "Stack resource ownership changed; deletion refused.",
            ));
        }
        match r.kind.as_str() {
            BUCKET => s3::remove(tx, stack, r)?,
            PARAM => {
                tx.execute(
                    "DELETE FROM aws_ssm_parameters WHERE region=? AND name=?",
                    [&stack.region, &r.physical_id],
                )?;
            }
            _ => return Err(internal()),
        }
        events::append(tx, host, stack, Some(r), "DELETE_COMPLETE", "")?;
    }
    tx.execute(
        "DELETE FROM aws_cfn_ownership WHERE stack_id=?",
        [&stack.id],
    )?;
    if tx.execute("DELETE FROM aws_cfn_stacks WHERE id=?", [&stack.id])? != 1 {
        return Err(internal());
    }
    events::finish(tx, host, stack, true)?;
    for r in &stack.resources {
        let remaining: i64 = if r.kind == BUCKET {
            tx.query_row(
                "SELECT count(*) FROM buckets WHERE name=?",
                [&r.physical_id],
                |r| r.get(0),
            )?
        } else {
            tx.query_row(
                "SELECT count(*) FROM aws_ssm_parameters WHERE region=? AND name=?",
                [&stack.region, &r.physical_id],
                |r| r.get(0),
            )?
        };
        if remaining != 0 {
            return Err(internal());
        }
    }
    Ok(String::new())
}
