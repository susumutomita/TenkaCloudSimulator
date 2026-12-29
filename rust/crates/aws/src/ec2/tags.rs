//! CreateTags / DeleteTags on native network resources (ec2_vpc_tag.go).
//! Validate the entire request, then every ARN, before loading the first row.
use super::{
    Failure, Result,
    store::{self, Declarations, NATIVE, Network, VPC},
};
use crate::parameters::wire::encode;
use rusqlite::{Transaction, params};
use std::collections::BTreeMap;
use tenka_sim_core::policy::{Decision, Snapshot};

#[cfg(test)]
mod tests;

#[derive(Debug)]
pub(super) struct Query {
    create: bool,
    dry_run: bool,
    targets: Vec<Target>,
    edits: BTreeMap<String, Option<String>>,
}

fn invalid(message: &str) -> Failure {
    Failure::invalid("InvalidParameterValue", message)
}

fn index(s: &str) -> Option<usize> {
    if s.len() > 3 || s.starts_with('0') || !s.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    s.parse().ok()
}

pub(crate) fn xml(s: &str) -> bool {
    !s.chars().any(
        |c| matches!(c,'\0'..='\u{8}'|'\u{b}'|'\u{c}'|'\u{e}'..='\u{1f}'|'\u{fffe}'|'\u{ffff}'),
    )
}
pub(super) fn pair(key: &str, value: &str) -> bool {
    (1..=128).contains(&key.len())
        && value.len() <= 256
        && !key.to_ascii_lowercase().starts_with("aws:")
        && xml(key)
        && xml(value)
}

#[derive(Debug)]
enum Target {
    Vpc(String),
    Subnet(String),
    Gateway(String),
    RouteTable(String),
    Security(String),
    Acl(String),
    Block(&'static str, String),
}
impl Target {
    fn id(&self) -> &str {
        match self {
            Self::Vpc(id)
            | Self::Subnet(id)
            | Self::Gateway(id)
            | Self::RouteTable(id)
            | Self::Security(id)
            | Self::Block(_, id)
            | Self::Acl(id) => id,
        }
    }
    fn arn(&self, region: &str) -> String {
        let kind = match self {
            Self::Vpc(_) => "vpc",
            Self::Subnet(_) => "subnet",
            Self::Gateway(_) => "internet-gateway",
            Self::RouteTable(_) => "route-table",
            Self::Security(_) => "security-group",
            Self::Acl(_) => "network-acl",
            Self::Block(kind, _) => kind,
        };
        super::resource_arn(region, kind, self.id())
    }
}

fn target(id: &str) -> Result<Target> {
    let hex = |s: &str| s.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'));
    for (prefix, kind, code) in [
        ("snap-", "snapshot", "InvalidSnapshotID.Malformed"),
        ("vol-", "volume", "InvalidVolumeID.Malformed"),
    ] {
        if id.starts_with(prefix) {
            return if super::selection::blocks::valid(id, kind == "snapshot") {
                Ok(Target::Block(kind, id.into()))
            } else {
                Err(Failure::invalid(
                    code,
                    &format!("A ResourceId is not a valid {kind} ID."),
                ))
            };
        }
    }
    if let Some(s) = id.strip_prefix("subnet-") {
        return if matches!(s.len(), 8 | 17) && hex(s) {
            Ok(Target::Subnet(id.into()))
        } else {
            Err(Failure::invalid(
                "InvalidSubnetID.Malformed",
                "A ResourceId is not a valid subnet ID.",
            ))
        };
    }
    if let Some(s) = id.strip_prefix("igw-") {
        return if matches!(s.len(), 8 | 17) && hex(s) {
            Ok(Target::Gateway(id.into()))
        } else {
            Err(Failure::invalid(
                "InvalidInternetGatewayID.Malformed",
                "A ResourceId is not a valid internet-gateway ID.",
            ))
        };
    }
    if let Some(s) = id.strip_prefix("rtb-") {
        return if matches!(s.len(), 8 | 17) && hex(s) {
            Ok(Target::RouteTable(id.into()))
        } else {
            Err(Failure::invalid(
                "InvalidRouteTableID.Malformed",
                "A ResourceId is not a valid route-table ID.",
            ))
        };
    }
    if let Some(s) = id.strip_prefix("sg-") {
        return if matches!(s.len(), 8 | 17) && hex(s) {
            Ok(Target::Security(id.into()))
        } else {
            Err(Failure::invalid(
                "InvalidGroupId.Malformed",
                "A ResourceId is not a valid security-group ID.",
            ))
        };
    }
    if let Some(s) = id.strip_prefix("acl-") {
        return if matches!(s.len(), 8 | 17) && hex(s) {
            Ok(Target::Acl(id.into()))
        } else {
            Err(Failure::invalid(
                "InvalidNetworkAclId.Malformed",
                "A ResourceId is not a valid network-acl ID.",
            ))
        };
    }
    if let Some(s) = id.strip_prefix("vpc-") {
        return if (8..=17).contains(&s.len()) && hex(s) {
            Ok(Target::Vpc(id.into()))
        } else {
            Err(Failure::invalid(
                "InvalidVpcID.Malformed",
                "A ResourceId is not a valid vpc ID.",
            ))
        };
    }
    Err(Failure::invalid(
        "InvalidID",
        "A ResourceId is not the ID of a VPC, subnet, internet gateway, route table, security group, network ACL, volume or snapshot, or of a resource of services.catalog ec2.",
    ))
}

pub(super) fn parse(
    action: &str,
    fields: &BTreeMap<String, Vec<String>>,
    raw: &[u8],
) -> Result<Query> {
    let create = action == "CreateTags";
    let mut dry_run = false;
    let mut ids = BTreeMap::new();
    let mut entries: BTreeMap<usize, [Option<&str>; 2]> = BTreeMap::new();
    for (key, values) in fields {
        let [value] = values.as_slice() else {
            return Err(invalid("Tag query parameters must be sent once."));
        };
        let value = value.as_str();
        match key.as_str() {
            "Action" | "Version" => continue,
            "DryRun" => {
                dry_run = value
                    .parse()
                    .map_err(|_| invalid("DryRun must be true or false."))?;
                continue;
            }
            _ => {}
        }
        if let Some(n) = key.strip_prefix("ResourceId.").and_then(index) {
            ids.insert(n, value);
        } else if let Some((n, field)) = key
            .strip_prefix("Tag.")
            .and_then(|s| s.split_once('.'))
            .and_then(|(n, field)| {
                Some((
                    index(n)?,
                    match field {
                        "Key" => 0,
                        "Value" => 1,
                        _ => return None,
                    },
                ))
            })
        {
            entries.entry(n).or_default()[field] = Some(value);
        } else {
            return Err(Failure::invalid(
                "UnknownParameter",
                &format!("The parameter {key} is not recognized."),
            ));
        }
    }
    if ids.is_empty() || entries.values().any(|e| e[0].is_none()) || create && entries.is_empty() {
        return Err(Failure::invalid(
            "MissingParameter",
            "The request must contain ResourceId.N, and Tag.N.Key for every tag; CreateTags needs a tag.",
        ));
    }
    if ids.len() > 100 {
        return Err(invalid(
            "The simulator changes the tags of at most 100 resources per request.",
        ));
    }
    let targets = (1..=ids.len())
        .map(|i| target(ids.get(&i).copied().unwrap_or_default()))
        .collect::<Result<_>>()?;
    let mut edits = BTreeMap::new();
    let raw_values = super::input::values_with_prefix(raw, "Tag.");
    let mut keys = std::collections::BTreeSet::new();
    for (offset, (n, [key, value])) in entries.into_iter().enumerate() {
        if n != offset + 1 {
            return Err(invalid("Tags must be numbered from 1 without gaps."));
        }
        if create && value.is_none() {
            return Err(Failure::invalid(
                "MissingParameter",
                "CreateTags requires an explicit value, which may be empty, for every tag.",
            ));
        }
        let encoded = raw_values
            .get(&format!("Tag.{n}.Key"))
            .map_or(&[][..], Vec::as_slice);
        if !keys.insert(encoded) {
            return Err(invalid("Every tag key may be sent once."));
        }
        edits.insert(key.unwrap_or_default().to_owned(), value.map(str::to_owned));
    }
    // form_urlencoded replaces malformed bytes. A literal U+FFFD is legal,
    // so validate the original encoded form before admitting its decoded tags.
    if edits.len() > 50
        || edits
            .iter()
            .any(|(k, v)| !pair(k, v.as_deref().unwrap_or_default()))
        || percent_encoding::percent_decode(raw).decode_utf8().is_err()
    {
        return Err(invalid(
            "At most 50 tags are changed at once. Tags must be valid XML text; keys are 1–128 UTF-8 bytes, values are at most 256 bytes, and aws: keys are reserved.",
        ));
    }
    Ok(Query {
        create,
        dry_run,
        targets,
        edits,
    })
}

fn load_vpc(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Network> {
    let v = store::read(tx, region, id)?
        .filter(|v| v.kind == VPC)
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidVpcID.NotFound",
                "The parent VPC does not exist in this region.",
            )
        })?;
    if v.stack_id != NATIVE {
        return Err(Failure::invalid(
            "UnsupportedOperation",
            "Native tag operations cannot change a CloudFormation-owned VPC.",
        ));
    }
    store::verify_main(tx, &v, &Declarations::new(tx, region)?)?;
    if v.tags
        .as_ref()
        .is_some_and(|t| t.len() > 50 || t.iter().any(|(k, v)| !pair(k, v)))
    {
        return Err(Failure::internal());
    }
    Ok(v)
}

fn load_subnet(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Network> {
    let row = store::read(tx, region, id)?
        .filter(|v| v.kind == "AWS::EC2::Subnet")
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidSubnetID.NotFound",
                "The subnet does not exist in this region.",
            )
        })?;
    if row.stack_id != NATIVE {
        return Err(Failure::invalid(
            "UnsupportedOperation",
            "Native tag operations cannot change a CloudFormation-owned subnet.",
        ));
    }
    super::subnet::readback(tx, &row)?;
    let declared = Declarations::new(tx, region)?;
    declared.unclaimed(tx, region, id)?;
    let parent = store::load(tx, region, &row.vpc_id)?;
    store::verify_main(tx, &parent, &declared)?;
    Ok(row)
}

fn load_gateway(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Network> {
    let row = store::read(tx, region, id)?
        .filter(|v| v.kind == super::gateway::KIND)
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidInternetGatewayID.NotFound",
                "No internet gateway with that ID exists in this region.",
            )
        })?;
    if row.stack_id != NATIVE {
        return Err(Failure::invalid(
            "UnsupportedOperation",
            "Native tag operations cannot change a CloudFormation-owned internet gateway.",
        ));
    }
    if !super::gateway::valid(&row) {
        return Err(Failure::internal());
    }
    Declarations::new(tx, region)?.unclaimed(tx, region, id)?;
    Ok(row)
}

fn load_table(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Network> {
    let row = store::read(tx, region, id)?
        .filter(|v| v.kind == store::TABLE)
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidRouteTableID.NotFound",
                "The route table does not exist in this region.",
            )
        })?;
    if row.stack_id != NATIVE {
        return Err(Failure::invalid(
            "UnsupportedOperation",
            "Native tag operations cannot change a CloudFormation-owned route table.",
        ));
    }
    if store::main_id("rtb-", region, &row.vpc_id) == id {
        return Err(Failure::invalid(
            "UnsupportedOperation",
            "Tags on a VPC's main route table are not supported in this simulator.",
        ));
    }
    super::routes::mutation::read(tx, region, id)
}

fn load(tx: &Transaction<'_>, region: &str, target: &Target) -> Result<(Network, String)> {
    let id = target.id();
    let v = match target {
        Target::Security(_) => super::security::read(tx, region, id).map_err(|mut f| {
            if f.code == "UnsupportedOperation" {
                f.message =
                    "Native tag operations cannot change a CloudFormation-owned security group."
                        .into();
            }
            f
        })?,
        Target::Block(..) => return Err(Failure::internal()),
        Target::Acl(_) => super::acl::tag_target(tx, region, id)?,
        Target::Vpc(_) => load_vpc(tx, region, id)?,
        Target::Subnet(_) => load_subnet(tx, region, id)?,
        Target::Gateway(_) => load_gateway(tx, region, id)?,
        Target::RouteTable(_) => load_table(tx, region, id)?,
    };
    let prior: String = tx.query_row(
        "SELECT document FROM aws_ec2_network_resources WHERE region=? AND id=?",
        [region, id],
        |r| r.get(0),
    )?;
    if prior != encode(&v) {
        return Err(Failure::internal());
    }
    Ok((v, prior))
}

impl Query {
    pub(super) fn change(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        policy: &Snapshot,
        now: i64,
    ) -> Result<()> {
        let permission = if self.create {
            "ec2:CreateTags"
        } else {
            "ec2:DeleteTags"
        };
        for target in &self.targets {
            let arn = target.arn(region);
            if policy.decision(permission, &arn) != Decision::Allowed {
                return Err(Failure::denied(
                    "UnauthorizedOperation",
                    &format!("You are not authorized to perform {permission} on {arn}."),
                ));
            }
        }
        for target in &self.targets {
            self.update(tx, region, target, now).map_err(|mut f| {
                if f.status == 500 {
                    f.message =
                        "Local resource tags are unavailable; no tag change was acknowledged."
                            .into();
                }
                f
            })?;
        }
        // DryRun still checks quotas and write acknowledgements. The caller
        // drops the whole transaction on any error, including this 412.
        if self.dry_run {
            return Err(Failure {
                status: 412,
                ..Failure::invalid(
                    "DryRunOperation",
                    "Request would have succeeded, but DryRun flag is set.",
                )
            });
        }
        Ok(())
    }
    fn update(&self, tx: &Transaction<'_>, region: &str, target: &Target, now: i64) -> Result<()> {
        let apply = |tags: &mut BTreeMap<String, String>| {
            if !self.create && self.edits.is_empty() {
                tags.clear();
            }
            for (key, value) in &self.edits {
                if self.create {
                    tags.insert(key.clone(), value.clone().unwrap_or_default());
                } else if value.is_none() || tags.get(key) == value.as_ref() {
                    tags.remove(key);
                }
            }
        };
        if let Target::Block(kind, id) = target {
            return Ok(crate::ebs::change_tags(tx, kind, region, id, now, apply)?);
        }
        let (mut row, prior) = load(tx, region, target)?;
        let tags = row.tags.get_or_insert_with(BTreeMap::new);
        let old = tags.clone();
        apply(tags);
        if *tags == old {
            return Ok(());
        }
        if tags.len() > 50 {
            return Err(Failure::invalid(
                "TagLimitExceeded",
                "Local resources allow up to 50 tags.",
            ));
        }
        let next = encode(&row);
        // Child metadata edits must leave parents, links, and routes unchanged.
        let before = tx.total_changes();
        let n = tx.execute(
            "UPDATE aws_ec2_network_resources SET document=?
            WHERE region=? AND id=? AND kind=? AND stack_id=? AND revision=? AND document=?",
            params![next, region, row.id, row.kind, NATIVE, row.revision, prior],
        )?;
        if n != 1
            || (!matches!(target, Target::Vpc(_)) && tx.total_changes() != before + 1)
            || !load(tx, region, target).is_ok_and(|(_, saved)| saved == next)
        {
            return Err(Failure::internal());
        }
        Ok(())
    }
}
