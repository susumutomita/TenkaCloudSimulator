//! The registered operations of AWS CloudHSM: clusters without an HSM and
//! their backups. Adding an HSM needs a certificate signing request, and
//! initializing a cluster a certificate chain; neither is served yet.
use super::backups::{
    self, Fault, Operation,
    clusters::{self, Scope, TagOperation},
    copy,
};
use serde_json::{Value, json};
use std::{collections::BTreeMap, time::Duration};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, Plain},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    value::Failure,
};
use tenka_sim_rules::aws::REGIONS;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const HOOKS: &[Attachment] = &[
    ("cloudhsmv2.preflight", Hook::Preflight(preflight)),
    ("cloudhsmv2.CreateCluster", Hook::Handle(serve)),
    ("cloudhsmv2.DescribeClusters", Hook::Handle(serve)),
    ("cloudhsmv2.ModifyCluster", Hook::Handle(serve)),
    ("cloudhsmv2.DeleteCluster", Hook::Handle(serve)),
    ("cloudhsmv2.DescribeBackups", Hook::Handle(serve)),
    ("cloudhsmv2.CopyBackupToRegion", Hook::Handle(serve)),
    ("cloudhsmv2.DeleteBackup", Hook::Handle(serve)),
    ("cloudhsmv2.RestoreBackup", Hook::Handle(serve)),
    ("cloudhsmv2.ModifyBackupAttributes", Hook::Handle(serve)),
    ("cloudhsmv2.TagResource", Hook::Handle(serve)),
    ("cloudhsmv2.UntagResource", Hook::Handle(serve)),
    ("cloudhsmv2.ListTags", Hook::Handle(serve)),
];

/// The members that the functions read, besides those of the declaration.
fn members(operation: &str) -> &'static [&'static str] {
    match operation {
        "CreateCluster" => &[
            "HsmType",
            "Mode",
            "NetworkType",
            "BackupRetentionPolicy",
            "SourceBackupId",
            "TagList",
        ],
        "ModifyCluster" => &["BackupRetentionPolicy"],
        "DescribeClusters" | "DescribeBackups" => &["NextToken", "MaxResults"],
        "CopyBackupToRegion" => &["DestinationRegion", "TagList"],
        "ModifyBackupAttributes" => &["NeverExpires"],
        "TagResource" => &["TagList"],
        "UntagResource" => &["TagKeyList"],
        _ => &[],
    }
}

fn elapsed(now: OffsetDateTime) -> std::result::Result<Duration, Fault> {
    let seconds = now
        .unix_timestamp()
        .try_into()
        .map_err(|_| Fault::Storage)?;
    Ok(Duration::new(seconds, now.nanosecond()))
}

fn preflight(q: &mut Lookup<'_, '_, '_, '_>) -> Result<()> {
    attach::within(
        q,
        |tx, region, now| backups::preflight(tx, region, elapsed(now)?),
        refusal("the request"),
    )
}

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let operation = q.call.name;
    attach::only(q, members(operation))?;
    let id = match operation {
        "CreateCluster" => attach::issue(q, "base32:11:cluster-")?,
        "CopyBackupToRegion" => attach::issue(q, "base32:11:backup-")?,
        _ => String::new(),
    };
    let out = attach::plainly(q, input, |call| run(call, &id), refusal(operation))?;
    match operation {
        "DescribeClusters" => attach::page(q, input, "Clusters", out),
        "DescribeBackups" => attach::page(q, input, "Backups", out),
        _ => Ok(out),
    }
}

fn run(call: &Plain<'_, '_>, id: &str) -> std::result::Result<Value, Fault> {
    let now = elapsed(OffsetDateTime::parse(call.now, &Rfc3339).map_err(|_| Fault::Storage)?)?;
    let (tx, input, allow) = (call.tx, call.input, call.allow);
    let scope = Scope {
        account: call.account,
        region: call.region,
    };
    let change = |operation| {
        let backup = input["BackupId"].as_str().ok_or(Fault::Invalid)?;
        let arn = clusters::arn(&scope, "backup", backup);
        backups::change(tx, call.region, &arn, now, operation, allow)
    };
    match call.operation {
        "CreateCluster" => clusters::create(tx, &scope, input, id, now, allow),
        "ModifyCluster" => clusters::modify(tx, &scope, input, allow),
        "DeleteCluster" => {
            let cluster = input["ClusterId"].as_str().ok_or(Fault::Invalid)?;
            clusters::delete(tx, &scope, cluster, allow)
        }
        "DescribeClusters" => {
            let listed = clusters::describe(tx, &scope, &filters(input)?, allow)?;
            Ok(json!({ "Clusters": listed }))
        }
        "DescribeBackups" => {
            let shared = input["Shared"] == true;
            let listed = backups::describe(tx, call.region, &filters(input)?, shared, allow)?;
            Ok(json!({ "Backups": listed }))
        }
        "CopyBackupToRegion" => copy::run(tx, &scope, REGIONS, input, id, now, allow),
        "DeleteBackup" => change(Operation::Delete),
        "RestoreBackup" => change(Operation::Restore),
        "ModifyBackupAttributes" => change(Operation::Modify(input["NeverExpires"] == true)),
        "TagResource" => clusters::resource_tags(tx, &scope, input, TagOperation::Tag, allow),
        "UntagResource" => clusters::resource_tags(tx, &scope, input, TagOperation::Untag, allow),
        "ListTags" => clusters::resource_tags(tx, &scope, input, TagOperation::List, allow),
        _ => Err(Fault::Storage),
    }
}

fn filters(input: &Value) -> std::result::Result<BTreeMap<String, Vec<String>>, Fault> {
    match input.get("Filters") {
        Some(filters) => Ok(serde_json::from_value(filters.clone())?),
        None => Ok(BTreeMap::new()),
    }
}

fn refusal(operation: &str) -> impl FnOnce(Fault) -> Option<Failure> {
    let message = match operation {
        "CreateCluster" => {
            "A cluster needs HsmType hsm2m.medium, Mode FIPS or NON_FIPS, no DUALSTACK, a retention of 7 to 379 days, at most one subnet per Availability Zone of one VPC, and a READY backup of the same mode."
        }
        "ModifyCluster" => "BackupRetentionPolicy needs Type DAYS and a Value from 7 to 379.",
        "DescribeClusters" | "DescribeBackups" => "The filter is not supported by this operation.",
        "CopyBackupToRegion" => {
            "A READY backup can be copied to another Region of this simulator only."
        }
        "RestoreBackup" => "Only a backup in the PENDING_DELETION state can be restored.",
        "DeleteBackup" | "ModifyBackupAttributes" => "The backup must be READY.",
        _ => "The request is not valid for AWS CloudHSM in the simulator.",
    };
    move |fault| {
        let (kind, message) = match fault {
            Fault::Invalid => ("validation", message),
            Fault::Missing => ("notfound", "The resource does not exist in this Region."),
            Fault::Dependents => ("dependents", "The cluster still has HSMs."),
            Fault::Limit => (
                "limit",
                "The quota of clusters, backups or tags of this Region is used up.",
            ),
            Fault::Denied | Fault::Storage => return None,
        };
        Some(attach::fault(kind, "", message))
    }
}
