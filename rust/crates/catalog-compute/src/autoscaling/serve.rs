//! The registered operations of Amazon EC2 Auto Scaling.
use super::{
    group::{self, AuthorizedGroup, Change, Error, list, policy},
    launch,
};
use rusqlite::Transaction;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, Plain},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    store::{self, Row, read, write},
    value::Failure,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

const SERVICE: &str = "autoscaling";
const GROUP: &str = "autoScalingGroup";

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "autoscaling.CreateLaunchConfiguration.check",
        Hook::Check(launch_create),
    ),
    (
        "autoscaling.DescribeLaunchConfigurations.check",
        Hook::Check(launch_list),
    ),
    (
        "autoscaling.DeleteLaunchConfiguration.checkInUse",
        Hook::Stored(launch_unused),
    ),
    ("autoscaling.CreateAutoScalingGroup", Hook::Handle(serve)),
    ("autoscaling.DescribeAutoScalingGroups", Hook::Handle(serve)),
    ("autoscaling.UpdateAutoScalingGroup", Hook::Handle(serve)),
    ("autoscaling.DeleteAutoScalingGroup", Hook::Handle(serve)),
    ("autoscaling.SetDesiredCapacity", Hook::Handle(serve)),
    ("autoscaling.PutScalingPolicy", Hook::Handle(serve)),
    ("autoscaling.DescribePolicies", Hook::Handle(serve)),
    ("autoscaling.DeletePolicy", Hook::Handle(serve)),
    ("autoscaling.ExecutePolicy", Hook::Handle(serve)),
];

fn launch_create(input: &mut Fields) -> Checked {
    let input = attach::plain(input).map_err(|_| attach::internal())?;
    launch::check_create(&input).map_err(launch_refusal)
}

/// The check also gives the list its page size.
fn launch_list(input: &mut Fields) -> Checked {
    let mut plain = attach::plain(input).map_err(|_| attach::internal())?;
    launch::check_describe(&mut plain).map_err(launch_refusal)?;
    *input = attach::document(&plain)?;
    Ok(())
}

fn launch_unused(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    launch::check_delete(tx, &row.region, &row.name).map_err(launch_refusal)?;
    Ok(())
}

fn launch_refusal(error: launch::Error) -> Failure {
    match error {
        launch::Error::InvalidParameterValue(message) => attach::fault("validation", "", message),
        launch::Error::ResourceInUseFault(message) => {
            attach::fault("dependents", "ResourceInUseFault", message)
        }
        launch::Error::Storage => attach::internal(),
    }
}

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = attach::issue(q, "uuid")?;
    attach::plainly(q, input, |call| run(call, id), refusal)
}

fn run(call: &Plain<'_, '_>, id: String) -> std::result::Result<Value, Error> {
    let (tx, input, region, allow) = (call.tx, call.input, call.region, call.allow);
    let now = OffsetDateTime::parse(call.now, &Rfc3339).map_err(|_| Error::Storage)?;
    let now = (now.unix_timestamp_nanos() / 1_000_000) as i64;
    let action = format!("autoscaling:{}", call.operation);
    match call.operation {
        "CreateAutoScalingGroup" => create(call, &action, &id)?,
        "DescribeAutoScalingGroups" => return list::groups(tx, region, input, allow),
        "DescribePolicies" => return policy::describe(tx, region, input, allow),
        "UpdateAutoScalingGroup" => {
            group::check_update(input)?;
            change(call, &action, Change::Settings(input), now)?;
        }
        "SetDesiredCapacity" => {
            let capacity = input["DesiredCapacity"].as_i64().ok_or(Error::Corrupt)?;
            group::check_desired(capacity)?;
            let honor_cooldown = input["HonorCooldown"] == true;
            let desired = Change::Desired {
                capacity,
                honor_cooldown,
            };
            change(call, &action, desired, now)?;
        }
        "DeleteAutoScalingGroup" => {
            let found = authorized(call, &action)?;
            group::delete_authorized(tx, region, &found.name, found.seq, &found.arn)?;
        }
        "PutScalingPolicy" => {
            let put = policy::check_put(input)?;
            let found = authorized(call, &action)?;
            return put.apply(
                tx,
                &owner(&found),
                call.account,
                || id,
                |tx, new| {
                    let name = new.document["PolicyName"].as_str().unwrap_or_default();
                    let (name, document) = (name.to_owned(), document(&new.document)?);
                    if new.generation.is_some() {
                        return replace(tx, &new.arn, new.generation, document);
                    }
                    let row = Row {
                        kind: "scalingPolicy".into(),
                        parent: new.parent,
                        id: new.id,
                        name,
                        arn: new.arn,
                        document,
                        ..base(region)
                    };
                    insert(tx, row)
                },
            );
        }
        "DeletePolicy" => {
            policy::authorize_delete(tx, region, call.account, input, |arn| allow(&action, arn))?
                .apply(tx)?;
        }
        "ExecutePolicy" => {
            policy::authorize_execute(tx, region, call.account, input, |arn| allow(&action, arn))?
                .apply(tx, now, |tx, arn, generation, new| {
                    replace(tx, arn, Some(generation), document(&new)?)
                })?;
        }
        _ => return Err(Error::Storage),
    }
    Ok(json!({}))
}

fn base(region: &str) -> Row {
    Row {
        service: SERVICE.into(),
        region: region.into(),
        ..Row::default()
    }
}

fn arn(call: &Plain<'_, '_>, id: &str, name: &str) -> String {
    format!(
        "arn:aws:autoscaling:{}:{}:autoScalingGroup:{id}:autoScalingGroupName/{name}",
        call.region, call.account
    )
}

fn create(call: &Plain<'_, '_>, action: &str, id: &str) -> std::result::Result<(), Error> {
    let name = call.input["AutoScalingGroupName"]
        .as_str()
        .ok_or(Error::Corrupt)?;
    let (own, any) = (arn(call, id, name), arn(call, "*", name));
    group::create(call.input, &own, call.now)?;
    let tagged = call.input["Tags"]
        .as_array()
        .is_some_and(|tags| !tags.is_empty());
    if !(call.allow)(action, &any)
        || (tagged && !(call.allow)("autoscaling:CreateOrUpdateTags", &any))
    {
        return Err(Error::Denied);
    }
    group::create_authorized(
        call.tx,
        call.region,
        call.input,
        &own,
        call.now,
        |tx, new, tags| {
            let row = Row {
                kind: GROUP.into(),
                id: id.into(),
                name: name.into(),
                arn: own.clone(),
                document: document(&new)?,
                tags: serde_json::from_value(tags).map_err(|_| Error::Corrupt)?,
                ..base(call.region)
            };
            insert(tx, row)
        },
    )
}

/// The group that the request names, after IAM has allowed the action on it.
/// A name without a group is asked about as a name only.
fn authorized(call: &Plain<'_, '_>, action: &str) -> std::result::Result<Row, Error> {
    let name = call.input["AutoScalingGroupName"]
        .as_str()
        .ok_or(Error::Corrupt)?;
    let found = read::list(call.tx, SERVICE, call.region, GROUP, "")
        .map_err(failed)?
        .into_iter()
        .find(|row| row.name == name);
    let target = found
        .as_ref()
        .map_or_else(|| arn(call, "*", name), |row| row.arn.clone());
    if !(call.allow)(action, &target) {
        return Err(Error::Denied);
    }
    found.ok_or_else(|| {
        Error::Validation(format!(
            "AutoScalingGroup name not found - no Auto Scaling group named {name} exists in this Region."
        ))
    })
}

fn owner(row: &Row) -> AuthorizedGroup<'_> {
    AuthorizedGroup {
        region: &row.region,
        name: &row.name,
        seq: row.seq,
        arn: &row.arn,
    }
}

fn change(
    call: &Plain<'_, '_>,
    action: &str,
    change: Change<'_>,
    now: i64,
) -> std::result::Result<(), Error> {
    let found = authorized(call, action)?;
    owner(&found).change(call.tx, change, now, |tx, generation, new| {
        replace(tx, &found.arn, Some(generation), document(&new)?)
    })
}

fn document(value: &Value) -> std::result::Result<Fields, Error> {
    attach::document(value).map_err(|_| Error::Storage)
}

fn insert(tx: &Transaction<'_>, mut row: Row) -> std::result::Result<(), Error> {
    row.seq = write::next_seq(tx).map_err(failed)?;
    write::insert_row(tx, &row).map_err(failed)
}

fn replace(
    tx: &Transaction<'_>,
    arn: &str,
    generation: Option<i64>,
    document: Fields,
) -> std::result::Result<(), Error> {
    let mut row = read::find_arn(tx, SERVICE, arn).map_err(failed)?;
    if Some(row.generation) != generation {
        return Err(Error::Conflict);
    }
    row.document = document;
    write::update_row(tx, &row).map_err(failed)
}

fn failed(error: store::Error) -> Error {
    match error {
        store::Error::Stale => Error::Conflict,
        store::Error::Fault(fault) if fault.kind == "limit" => {
            Error::GroupLimit("The simulator catalog metadata budget is exhausted.")
        }
        _ => Error::Storage,
    }
}

fn refusal(error: Error) -> Option<Failure> {
    Some(match error {
        Error::Validation(message) => attach::fault("missing", "ValidationError", message),
        Error::LimitExceeded => attach::fault(
            "limit",
            "LimitExceededFault",
            "An Auto Scaling group has at most 50 tags, and a step scaling policy at most 20 step adjustments.",
        ),
        Error::AlreadyExists(message) => attach::fault("conflict", "AlreadyExistsFault", message),
        Error::GroupLimit(message) | Error::PolicyLimit(message) => {
            attach::fault("limit", "LimitExceededFault", message)
        }
        Error::Cooling { group, until_ms } => {
            let until = OffsetDateTime::from_unix_timestamp(until_ms.div_euclid(1000))
                .ok()
                .and_then(|time| time.format(&Rfc3339).ok())?;
            attach::fault(
                "conflict",
                "ScalingActivityInProgressFault",
                format!(
                    "Scaling activity is in progress and blocks this action: the cooldown of Auto Scaling group {group} ends at {until}."
                ),
            )
        }
        Error::InvalidNextToken => attach::fault(
            "token",
            "InvalidNextToken",
            "The NextToken value is not valid for this request.",
        ),
        Error::Conflict => attach::fault(
            "conflict",
            "ResourceContentionFault",
            "The group changed during the request; try again.",
        ),
        Error::Corrupt | Error::Storage | Error::Denied => return None,
    })
}
