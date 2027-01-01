//! Commit native resources, ownership and events together.
use super::{
    Error, Result, events, iam, internal,
    query::{Form, get},
    records::{self, Record, Resource},
    s3, vpc,
};
use rusqlite::{Transaction, params};
use tenka_sim_core::{
    Host,
    policy::{Decision, Snapshot},
};
const FUNCTION: &str = "AWS::Lambda::Function";
const LOG_GROUP: &str = "AWS::Logs::LogGroup";
const BUCKET: &str = "AWS::S3::Bucket";
const PARAM: &str = "AWS::SSM::Parameter";
pub(crate) fn authorize(policy: &Snapshot, action: &str, resource: &str) -> Result<()> {
    if policy.decision(action, resource) == Decision::Allowed {
        return Ok(());
    }
    Err(Error::denied(format!(
        "Identity policy does not allow {action} on {resource}."
    )))
}
pub(super) fn permissions(policy: &Snapshot, record: &Record, deleting: bool) -> Result<()> {
    for r in &record.resources {
        #[cfg(all(feature = "python", not(target_family = "wasm")))]
        if let Some(custom) = &r.custom {
            authorize(policy, "lambda:InvokeFunction", &custom.function)?;
            continue;
        }
        match r.kind.as_str() {
            super::instance::KIND => super::instance::permissions(policy, record, r, deleting)?,
            #[cfg(feature = "stack-rds")]
            k if super::rds::kind(k) => super::rds::permissions(policy, record, r, deleting)?,
            #[cfg(all(
                feature = "python",
                any(not(target_family = "wasm"), feature = "browser-stack")
            ))]
            k if super::api::kind(k) => super::api::permissions(policy, record, r, deleting)?,
            iam::ROLE | iam::POLICY | iam::PROFILE => iam::permissions(policy, r, deleting)?,
            #[cfg(all(
                feature = "python",
                any(not(target_family = "wasm"), feature = "browser-stack")
            ))]
            FUNCTION => {
                let arn = crate::lambda::store::arn(&record.region, &r.physical_id);
                if deleting {
                    authorize(policy, "lambda:DeleteFunction", &arn)?;
                } else {
                    authorize(
                        policy,
                        "iam:PassRole",
                        r.properties["Role"].as_str().unwrap_or_default(),
                    )?;
                    authorize(policy, "lambda:CreateFunction", &arn)?;
                    if r.properties["Tags"]
                        .as_array()
                        .is_some_and(|t| !t.is_empty())
                    {
                        authorize(policy, "lambda:TagResource", &arn)?;
                    }
                }
            }
            #[cfg(feature = "stack-ecr")]
            super::ecr::KIND => super::ecr::permissions(policy, record, r, deleting)?,
            super::origin::KIND => super::origin::permissions(policy, r, deleting)?,
            k if super::elb::kind(k) => super::elb::permissions(policy, record, r, deleting)?,
            super::ecs::KIND => super::ecs::permissions(policy, record, r, deleting)?,
            k if super::waf::kind(k) => super::waf::permissions(policy, record, r, deleting)?,
            vpc::KIND => vpc::permissions(policy, record, r, deleting)?,
            k if vpc::member(k) => {
                crate::ec2::gateway::stack_permissions(policy, record, r, deleting)?
            }
            LOG_GROUP => super::logs::permissions(policy, record, r, deleting)?,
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
pub(super) fn namespace(stack: &Record, r: &Resource) -> String {
    match r.kind.as_str() {
        super::instance::KIND => return format!("ec2-instance:{}", stack.region),
        #[cfg(feature = "stack-rds")]
        k if super::rds::kind(k) => return format!("rds:{}", stack.region),
        #[cfg(feature = "stack-ecr")]
        super::ecr::KIND => return format!("ecr:{}", stack.region),
        super::origin::KIND => "cloudfront-vpc-origin",
        k if super::elb::kind(k) => return format!("elasticloadbalancing:{}", stack.region),
        k if super::waf::kind(k) => return format!("wafv2:{}", stack.region),
        k if vpc::member(k) => return format!("ec2-network:{}", stack.region),
        FUNCTION => return format!("lambda:{}", stack.region),
        LOG_GROUP => return format!("logs:{}", stack.region),
        BUCKET | iam::ROLE => "",
        iam::PROFILE => "iam-instance-profile",
        iam::POLICY => "iam-managed-policy",
        _ => &stack.region,
    }
    .to_owned()
}
pub(super) fn conflict(e: rusqlite::Error, message: &str) -> Error {
    if e.sqlite_error_code() == Some(rusqlite::ErrorCode::ConstraintViolation) {
        Error("AlreadyExistsException", message.into())
    } else {
        internal()
    }
}

pub(super) fn insert(tx: &Transaction<'_>, host: &dyn Host, stack: &mut Record) -> Result<()> {
    records::insert(tx, stack)?;
    events::begin(tx, stack)?;
    events::append(tx, host, stack, None, "CREATE_IN_PROGRESS", "")?;
    for index in 0..stack.resources.len() {
        let r = &stack.resources[index];
        if r.custom.is_some() {
            continue;
        }
        // The instance starts after this transaction, see driver.rs.
        if r.kind != super::instance::KIND {
            events::append(tx, host, stack, Some(r), "CREATE_IN_PROGRESS", "")?;
        }
        if r.kind == super::instance::KIND {
            tx.execute("INSERT INTO aws_cfn_ownership(namespace,kind,physical_id,stack_id) VALUES(?,?,?,?)",params![namespace(stack,r),r.kind,r.physical_id,stack.id])?;
            continue;
        }
        #[cfg(feature = "stack-rds")]
        if super::rds::kind(&r.kind) {
            super::rds::create(tx, host, stack, r)?;
            if r.kind != super::rds::INSTANCE {
                events::append(tx, host, stack, Some(r), "CREATE_COMPLETE", "")?;
            }
            continue;
        }
        #[cfg(all(
            feature = "python",
            any(not(target_family = "wasm"), feature = "browser-stack")
        ))]
        if super::api::kind(&r.kind) {
            super::api::create(tx, host, stack, r)?;
            events::append(tx, host, stack, Some(r), "CREATE_COMPLETE", "")?;
            continue;
        }
        if r.kind == super::ecs::KIND {
            super::ecs::create(tx, host, stack, r)?;
            events::append(tx, host, stack, Some(r), "CREATE_COMPLETE", "")?;
            continue;
        }
        #[cfg(feature = "stack-ecr")]
        if r.kind == super::ecr::KIND {
            super::ecr::create(tx, host, stack, index)?;
            let r = &stack.resources[index];
            events::append(tx, host, stack, Some(r), "CREATE_COMPLETE", "")?;
            continue;
        }
        if super::elb::kind(&r.kind) {
            super::elb::create(tx, host, stack, r)?;
            events::append(tx, host, stack, Some(r), "CREATE_COMPLETE", "")?;
            continue;
        }
        if vpc::member(&r.kind) {
            vpc::create(tx, stack, r)?;
            events::append(tx, host, stack, Some(r), "CREATE_COMPLETE", "")?;
            continue;
        }
        if r.kind == super::origin::KIND || super::waf::kind(&r.kind) {
            if r.kind == super::origin::KIND {
                super::origin::create(tx, host, stack, index)?;
            } else {
                super::waf::create(tx, host, stack, index)?;
            }
            events::append(
                tx,
                host,
                stack,
                Some(&stack.resources[index]),
                "CREATE_COMPLETE",
                "",
            )?;
            continue;
        }
        if r.native_iam.is_some() {
            iam::claim(tx, stack, r)?;
            crate::roles::cfn::create(tx, host, &stack.id, &mut stack.resources[index])?;
            events::append(
                tx,
                host,
                stack,
                Some(&stack.resources[index]),
                "CREATE_COMPLETE",
                "",
            )?;
            continue;
        }
        let (sql, limit) = if r.kind == BUCKET {
            (
                "SELECT count(*) FROM buckets",
                tenka_sim_rules::store::MAX_BUCKETS,
            )
        } else if r.kind == FUNCTION {
            ("SELECT count(*) FROM aws_lambda_functions", 100)
        } else if r.kind == LOG_GROUP {
            ("SELECT count(*) FROM aws_logs_groups", 100)
        } else if r.kind == iam::ROLE {
            iam::check_legacy(tx, &r.physical_id)?;
            ("SELECT count(*) FROM identity_policies", 1000)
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
            iam::ROLE => {
                tx.execute(
                    "INSERT INTO identity_policies VALUES(?,?)",
                    params![
                        r.physical_id,
                        r.properties["SimulatorPolicy"]
                            .as_str()
                            .ok_or_else(internal)?
                    ],
                )
                .map_err(|e| conflict(e, REFUSAL))?;
            }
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
            #[cfg(all(
                feature = "python",
                any(not(target_family = "wasm"), feature = "browser-stack")
            ))]
            FUNCTION => {
                let mut f = crate::lambda::source::compile(
                    host,
                    &stack.region,
                    &stack.name,
                    &stack.id,
                    &r.logical_id,
                    &r.properties,
                )
                .map_err(|_| Error("AlreadyExistsException", REFUSAL.into()))?;
                f.name = r.physical_id.clone();
                crate::lambda::store::save(tx, host, &mut f, true, "").map_err(|e| {
                    if e.0 == "ServiceException" {
                        internal()
                    } else {
                        Error("AlreadyExistsException", REFUSAL.into())
                    }
                })?;
            }
            LOG_GROUP => super::logs::create(tx, host, stack, r)?,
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
    #[cfg(all(
        feature = "python",
        any(not(target_family = "wasm"), feature = "browser-stack")
    ))]
    super::api::save(tx, stack)?;
    let document = crate::shared::wire::encode(stack);
    tx.execute(
        "UPDATE aws_cfn_stacks SET document=? WHERE id=?",
        params![document, stack.id],
    )?;
    if stack.status != "CREATE_IN_PROGRESS" {
        events::finish(tx, host, stack, false)?;
    }
    crate::roles::cfn::check(tx, stack, "created")?;
    super::waf::check(tx, stack, false)?;
    iam::acknowledge(tx, stack, &document)?;
    for r in stack
        .resources
        .iter()
        .filter(|r| r.kind == super::instance::KIND)
    {
        super::instance::placement(tx, stack, r)?;
    }
    Ok(())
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
    #[cfg(all(feature = "python", not(target_family = "wasm")))]
    if super::driver::steps(stack) {
        let mut record = stack.clone();
        for (_, name) in form
            .iter()
            .filter(|(k, _)| k.starts_with("RetainResources."))
        {
            if record.status != "DELETE_FAILED" {
                return Err(Error::validation(
                    "RetainResources requires a stack in the DELETE_FAILED state.",
                ));
            }
            let target=record.resources.iter_mut().find(|r|r.logical_id==*name&&r.custom.is_some()).ok_or_else(||Error::validation(format!("RetainResources names {name}, which is not a custom resource of the stack. The simulator can retain only custom resources.")))?;
            target.retain = true;
        }
        free(tx, stack)?;
        events::save_token(tx, stack, token)?;
        super::driver::begin_delete(tx, host, &mut record)?;
        return Ok(String::new());
    }
    if form.keys().any(|k| k.starts_with("RetainResources.")) {
        return Err(Error::validation(
            "RetainResources requires a stack in the DELETE_FAILED state.",
        ));
    }
    free(tx, stack)?;
    events::begin(tx, stack)?;
    events::save_token(tx, stack, token)?;
    events::append(tx, host, stack, None, "DELETE_IN_PROGRESS", "")?;
    remove_native(tx, host, stack, true)?;
    Ok(String::new())
}

/// Refuse what the removal of a stack would refuse, before it begins.
fn free(tx: &Transaction<'_>, stack: &Record) -> Result<()> {
    super::waf::free(tx, stack)?;
    // The functions of custom resources may still empty a repository.
    #[cfg(feature = "stack-ecr")]
    if stack.resources.iter().all(|r| r.custom.is_none()) {
        super::ecr::check(tx, stack)?;
    }
    Ok(())
}

pub(super) fn remove_native(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack: &Record,
    deleting: bool,
) -> Result<()> {
    crate::roles::cfn::check(tx, stack, "before-delete")?;
    #[cfg(all(
        feature = "python",
        any(not(target_family = "wasm"), feature = "browser-stack")
    ))]
    super::api::check(tx, stack)?;
    for r in stack.resources.iter().rev() {
        if r.custom.is_some() {
            continue;
        }
        events::append(tx, host, stack, Some(r), "DELETE_IN_PROGRESS", "")?;
        let owned:i64=tx.query_row("SELECT count(*) FROM aws_cfn_ownership WHERE namespace=? AND kind=? AND physical_id=? AND stack_id=?",params![namespace(stack,r),r.kind,r.physical_id,stack.id],|r|r.get(0))?;
        if owned != 1 {
            return Err(Error::validation(
                "Stack resource ownership changed; deletion refused.",
            ));
        }
        match r.kind.as_str() {
            super::instance::KIND => super::machines::retire(tx, stack, r)?,
            #[cfg(all(
                feature = "python",
                any(not(target_family = "wasm"), feature = "browser-stack")
            ))]
            k if super::api::kind(k) => super::api::remove(tx, host, stack, r)?,
            #[cfg(feature = "stack-rds")]
            k if super::rds::kind(k) => super::rds::remove(tx, host, stack, r)?,
            #[cfg(feature = "stack-ecr")]
            super::ecr::KIND => super::ecr::remove(tx, stack, r)?,
            super::origin::KIND => super::origin::remove(tx, r)?,
            k if super::elb::kind(k) => super::elb::remove(tx, host, stack, r)?,
            k if super::waf::kind(k) => super::waf::remove(tx, stack, r)?,
            super::ecs::KIND if r.retain => {
                events::append(tx, host, stack, Some(r), "DELETE_SKIPPED", "")?;
                continue;
            }
            super::ecs::KIND => super::ecs::remove(tx, host, stack, r)?,
            _ if r.native_iam.is_some() => crate::roles::cfn::delete(tx, r)?,
            iam::ROLE => iam::delete_legacy(tx, &r.physical_id)?,
            #[cfg(all(
                feature = "python",
                any(not(target_family = "wasm"), feature = "browser-stack")
            ))]
            FUNCTION => {
                tx.execute(
                    "DELETE FROM aws_lambda_functions WHERE region=? AND name=?",
                    [&stack.region, &r.physical_id],
                )?;
            }
            k if vpc::member(k) => vpc::remove(tx, stack, r)?,
            LOG_GROUP => super::logs::delete(tx, stack, r)?,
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
    if deleting && tx.execute("DELETE FROM aws_cfn_stacks WHERE id=?", [&stack.id])? != 1 {
        return Err(internal());
    }
    if deleting {
        events::finish(tx, host, stack, true)?;
    }
    let remaining:i64=tx.query_row("SELECT (SELECT count(*) FROM aws_cfn_stacks WHERE id=?)+(SELECT count(*) FROM aws_cfn_ownership WHERE stack_id=?)",[&stack.id,&stack.id],|row|row.get(0))?;
    if remaining != i64::from(!deleting) {
        return Err(internal());
    }
    super::waf::check(tx, stack, true)?;
    crate::roles::cfn::check(tx, stack, "deleted")?;
    for r in &stack.resources {
        #[cfg(all(
            feature = "python",
            any(not(target_family = "wasm"), feature = "browser-stack")
        ))]
        if super::api::kind(&r.kind) {
            continue;
        }
        if matches!(r.kind.as_str(), super::ecs::KIND | super::instance::KIND)
            || super::waf::kind(&r.kind)
            || r.custom.is_some()
            || r.native_iam.is_some()
        {
            continue;
        }
        #[cfg(feature = "stack-rds")]
        if super::rds::kind(&r.kind) {
            if super::rds::remaining(tx, stack, r)? != 0 {
                return Err(internal());
            }
            continue;
        }
        #[cfg(feature = "stack-ecr")]
        if r.kind == super::ecr::KIND {
            super::ecr::removed(tx, stack, r)?;
            continue;
        }
        if super::elb::kind(&r.kind) {
            super::elb::removed(tx, stack, r)?;
            continue;
        }
        if vpc::member(&r.kind) {
            vpc::removed(tx, stack, r)?;
            continue;
        }
        if r.kind == LOG_GROUP {
            super::logs::removed(tx, stack, r)?;
            continue;
        }
        let remaining: i64 = if r.kind == super::origin::KIND {
            tx.query_row(
                "SELECT count(*) FROM aws_cloudfront_vpc_origins WHERE id=?",
                [&r.physical_id],
                |row| row.get(0),
            )?
        } else if r.kind == FUNCTION {
            tx.query_row(
                "SELECT count(*) FROM aws_lambda_functions WHERE region=? AND name=?",
                [&stack.region, &r.physical_id],
                |row| row.get(0),
            )?
        } else if r.kind == iam::ROLE {
            tx.query_row(
                "SELECT count(*) FROM identity_policies WHERE name=?",
                [&r.physical_id],
                |row| row.get(0),
            )?
        } else if r.kind == BUCKET {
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
    Ok(())
}

#[cfg(all(test, not(target_family = "wasm"), feature = "python"))]
#[test]
fn stack_pass_role_has_no_service_context() {
    use tenka_sim_core::policy::{Identities, Policy};
    let mut db = rusqlite::Connection::open_in_memory().unwrap();
    db.execute_batch(
        "CREATE TABLE identity_policies(name TEXT PRIMARY KEY, document TEXT NOT NULL)",
    )
    .unwrap();
    let role = "arn:aws:iam::111111111111:role/example";
    let stack = Record {
        region: "us-east-1".into(),
        resources: vec![Resource {
            kind: FUNCTION.into(),
            physical_id: "example".into(),
            properties: serde_json::json!({"Role":role}),
            ..Resource::default()
        }],
        ..Record::default()
    };
    let mut policy = serde_json::json!({"Version":"2012-10-17","Statement":[
        {"Effect":"Allow","Action":"lambda:CreateFunction","Resource":"*"},
        {"Effect":"Allow","Action":"iam:PassRole","Resource":role,"Condition":{"StringEquals":{"iam:PassedToService":"lambda.amazonaws.com"}}}
    ]});
    for conditional in [true, false] {
        if !conditional {
            policy["Statement"][1]
                .as_object_mut()
                .unwrap()
                .remove("Condition");
        }
        let parsed = Policy::parse(policy.to_string().as_bytes()).unwrap();
        Identities::new(&mut db).set("builder", &parsed).unwrap();
        let snapshot = Identities::snapshot_in(&db, "builder").unwrap();
        let context = std::collections::BTreeMap::from([(
            "iam:passedtoservice".into(),
            "lambda.amazonaws.com".into(),
        )]);
        assert_eq!(
            snapshot.decision_known("iam:PassRole", role, &context, &[]),
            Decision::Allowed
        );
        // Go internal/aws/policy_conditions.go documents this CloudFormation exception.
        assert_eq!(permissions(&snapshot, &stack, false).is_err(), conditional);
    }
}
