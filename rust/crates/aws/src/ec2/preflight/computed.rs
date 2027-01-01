//! Listings that are computed from the stored records: security group rules,
//! addresses, network interfaces with their addresses, and the tags of every
//! resource. Their cursor holds a position in the list.
use super::{
    Failure, Filter, Result, Row, after, damaged, digest, dry_run, filters, input::clip, output,
    read, spec,
};
use crate::cfn::records::Record;
use rusqlite::Transaction;
use serde_json::{Value, json};
use std::{collections::BTreeMap, sync::OnceLock};

const PAGE: i64 = 1000;
const INSTANCE: &str = "AWS::EC2::Instance";

pub(super) fn supported(action: &str) -> bool {
    matches!(
        action,
        "DescribeSecurityGroupRules"
            | "DescribeAddresses"
            | "DescribeNetworkInterfaces"
            | "DescribeTags"
    )
}

fn names(input: &Value, member: &str) -> Vec<String> {
    input[member]
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(Value::as_str)
        .map(String::from)
        .collect()
}

/// Keep the rows that a request names by one of their members, and refuse a
/// name that no row has.
fn named(rows: &mut Vec<Row>, names: &[String], member: &str, missing: &str) -> Result<()> {
    if let Some(name) = names
        .iter()
        .find(|name| !rows.iter().any(|row| row.doc[member] == name.as_str()))
    {
        return Err(Failure::invalid(
            missing,
            &format!("The {member} '{}' does not exist.", clip(name)),
        ));
    }
    if !names.is_empty() {
        rows.retain(|row| names.iter().any(|name| row.doc[member] == name.as_str()));
    }
    Ok(())
}

/// The address is the only record of an association, so the two listings cannot
/// disagree.
fn associate(interfaces: &mut [Row], addresses: &[Row]) {
    for row in interfaces {
        let id = row.identities[0].clone();
        let mut primary = None;
        for item in row.doc["PrivateIpAddresses"]
            .as_array_mut()
            .into_iter()
            .flatten()
            .filter(|item| item.is_object())
        {
            let Some(address) = addresses.iter().find(|a| {
                a.doc["NetworkInterfaceId"] == id.as_str()
                    && a.doc["PrivateIpAddress"] == item["PrivateIpAddress"]
            }) else {
                continue;
            };
            let association = json!({"AllocationId":address.identities[0],"AssociationId":address.doc["AssociationId"],
                "PublicIp":address.doc["PublicIp"],"IpOwnerId":tenka_sim_rules::aws::ACCOUNT});
            if item["Primary"] == true {
                primary = Some(association.clone());
            }
            item["Association"] = association;
        }
        if let Some(association) = primary {
            row.doc["Association"] = association;
        }
    }
}

type Tagged = (String, &'static str, BTreeMap<String, String>);

fn stored(text: &str) -> Result<BTreeMap<String, String>> {
    let document: Value = serde_json::from_str(text).map_err(|_| Failure::internal())?;
    match document.get("Tags") {
        None | Some(Value::Null) => Ok(BTreeMap::new()),
        Some(tags) => serde_json::from_value(tags.clone()).map_err(|_| Failure::internal()),
    }
}

/// The resources of the native stores, also those of CloudFormation stacks.
fn native(tx: &Transaction<'_>, region: &str) -> Result<Vec<Tagged>> {
    let mut out = vec![];
    let mut add = |query: &str, args: &[&str], kinds: &[(&str, &'static str)]| -> Result<()> {
        let mut statement = tx.prepare(query)?;
        let mut rows = statement.query(rusqlite::params_from_iter(args))?;
        while let Some(row) = rows.next()? {
            let tags = stored(&row.get::<_, String>(2)?)?;
            let kind: String = row.get(1)?;
            if let Some((_, name)) = kinds.iter().find(|(stored, _)| *stored == kind) {
                out.push((row.get(0)?, *name, tags));
            }
        }
        Ok(())
    };
    add(
        "SELECT id,kind,document FROM aws_ec2_network_resources WHERE region=?",
        &[region],
        &[
            ("AWS::EC2::VPC", "vpc"),
            ("AWS::EC2::Subnet", "subnet"),
            ("AWS::EC2::InternetGateway", "internet-gateway"),
            ("AWS::EC2::RouteTable", "route-table"),
            ("AWS::EC2::SecurityGroup", "security-group"),
            ("AWS::EC2::NetworkAcl", "network-acl"),
        ],
    )?;
    add(
        "SELECT id,kind,document FROM aws_ebs_resources WHERE region=? AND json_extract(document,'$.Bin') IS NULL",
        &[region],
        &[("volume", "volume"), ("snapshot", "snapshot")],
    )?;
    // The listing of the instances checks their placement first.
    crate::ec2::instances::list(tx, region, None)?;
    let mut statement = tx.prepare(
        "SELECT o.physical_id,s.document FROM aws_cfn_ownership o JOIN aws_cfn_stacks s ON s.id=o.stack_id
        WHERE o.namespace=? AND o.kind=? AND s.region=?",
    )?;
    let mut rows =
        statement.query([format!("ec2-instance:{region}").as_str(), INSTANCE, region])?;
    while let Some(row) = rows.next()? {
        let id: String = row.get(0)?;
        let stack: Record =
            serde_json::from_str(&row.get::<_, String>(1)?).map_err(|_| Failure::internal())?;
        let entry = stack
            .resources
            .iter()
            .find(|r| r.kind == INSTANCE && r.physical_id == id)
            .ok_or_else(Failure::internal)?;
        if entry.launch.is_empty() && stack.resources.iter().any(|r| r.custom.is_some()) {
            continue;
        }
        let tags =
            crate::cfn::vpc::tags(&entry.properties["Tags"]).map_err(|_| Failure::internal())?;
        out.push((id, "instance", tags));
    }
    Ok(out)
}

/// The type of each catalog kind is the first part of its ARN's resource.
fn kinds() -> &'static BTreeMap<String, String> {
    static KINDS: OnceLock<BTreeMap<String, String>> = OnceLock::new();
    KINDS.get_or_init(|| {
        super::catalog()["Resources"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(|resource| {
                let name = resource["ARN"].as_str()?.rsplit(':').next()?;
                Some((
                    resource["Kind"].as_str()?.into(),
                    name.split('/').next()?.into(),
                ))
            })
            .collect()
    })
}

/// Every tag of the Region's EC2 resources, whichever store keeps the resource,
/// by resource ID and key.
fn tags(tx: &Transaction<'_>, region: &str) -> Result<Vec<Row>> {
    let mut all = native(tx, region)?
        .into_iter()
        .map(|(id, kind, tags)| (id, kind.to_owned(), tags))
        .collect::<Vec<_>>();
    for (kind, name) in kinds() {
        for row in read(tx, region, kind, true)? {
            let [id, ..] = row.identities;
            all.push((id, name.clone(), row.tags));
        }
    }
    all.sort();
    Ok(all
        .into_iter()
        .flat_map(|(id, kind, tags)| {
            tags.into_iter().map(move |(key, value)| Row {
                doc: json!({"Key":key,"ResourceId":id,"ResourceType":kind,"Value":value}),
                tags: BTreeMap::from([(key, value)]),
                ..Row::default()
            })
        })
        .collect())
}

fn tag_filters(input: &Value) -> Result<(Vec<Filter>, BTreeMap<String, String>)> {
    let paths = [
        ("key", "Key"),
        ("resource-id", "ResourceId"),
        ("resource-type", "ResourceType"),
        ("value", "Value"),
    ]
    .map(|(name, path)| (name.to_owned(), path.to_owned()))
    .into();
    let found = filters(input, &paths)?;
    if found.iter().any(|filter| filter.name == "tag-key") {
        return Err(Failure::invalid(
            "InvalidParameterValue",
            "DescribeTags has no filter 'tag-key'; use key.",
        ));
    }
    Ok((found, paths))
}

pub(super) fn page(
    tx: &Transaction<'_>,
    region: &str,
    action: &str,
    mut input: Value,
    grant: impl FnOnce() -> Result<()>,
) -> Result<String> {
    let args = input.as_object_mut().ok_or_else(Failure::internal)?;
    let dry = args.remove("DryRun") == Some(Value::Bool(true));
    let token = args.remove("NextToken").unwrap_or_default();
    let max = args.remove("MaxResults").and_then(|n| n.as_i64());
    let (mut rows, filters, paths) = if action == "DescribeTags" {
        grant()?;
        let (filters, paths) = tag_filters(&input)?;
        let rows = tags(tx, region).map_err(damaged)?;
        // The model of this operation alone has no bounds.
        if max.is_some_and(|n| !(5..=PAGE).contains(&n)) {
            return Err(Failure::invalid(
                "InvalidParameterValue",
                "MaxResults must be from 5 to 1000.",
            ));
        }
        (rows, filters, paths)
    } else {
        let spec = spec(action)?;
        let filters = filters(&input, &spec.paths)?;
        grant()?;
        let ids = names(&input, &spec.names);
        let interfaces = action == "DescribeNetworkInterfaces";
        if max.is_some() && !ids.is_empty() {
            return Err(Failure::invalid(
                "InvalidParameterCombination",
                &if interfaces {
                    "MaxResults cannot be used with network interface IDs.".to_owned()
                } else {
                    format!(
                        "The parameter {} cannot be used with the parameter MaxResults",
                        spec.names
                    )
                },
            ));
        }
        let mut rows = read(tx, region, &spec.kind, true).map_err(damaged)?;
        named(
            &mut rows,
            &ids,
            spec.names.trim_end_matches('s'),
            &spec.missing,
        )?;
        if action == "DescribeAddresses" {
            let addresses = names(&input, "PublicIps");
            named(&mut rows, &addresses, "PublicIp", "InvalidAddress.NotFound")?;
        }
        if interfaces {
            let addresses = spec_kind("DescribeAddresses")?;
            associate(
                &mut rows,
                &read(tx, region, addresses, true).map_err(damaged)?,
            );
        }
        (rows, filters, spec.paths.clone())
    };
    rows.retain(|row| filters.iter().all(|f| row.selected(f, &paths)));
    let limit = if action == "DescribeAddresses" {
        rows.len()
    } else {
        max.unwrap_or(PAGE) as usize
    };
    let prefix = digest(action, region, &input);
    let start = (after(&token, &prefix)? as usize).min(rows.len());
    let end = start.saturating_add(limit).min(rows.len());
    let next = (end < rows.len()).then(|| format!("{prefix}{end:016x}"));
    if dry {
        return Err(dry_run());
    }
    output::render(action, &rows[start..end].iter().collect::<Vec<_>>(), next)
}

fn spec_kind(action: &str) -> Result<&'static str> {
    Ok(&spec(action)?.kind)
}
