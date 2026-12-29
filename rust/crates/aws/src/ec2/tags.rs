//! CreateTags / DeleteTags on native VPCs. See internal/aws/ec2_vpc_tag.go.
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
    targets: Vec<String>,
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

fn xml(s: &str) -> bool {
    !s.chars().any(
        |c| matches!(c,'\0'..='\u{8}'|'\u{b}'|'\u{c}'|'\u{e}'..='\u{1f}'|'\u{fffe}'|'\u{ffff}'),
    )
}
fn pair(key: &str, value: &str) -> bool {
    (1..=128).contains(&key.len())
        && value.len() <= 256
        && !key.to_ascii_lowercase().starts_with("aws:")
        && xml(key)
        && xml(value)
}

fn target(id: &str) -> Result<String> {
    let Some(suffix) = id.strip_prefix("vpc-") else {
        return Err(Failure::invalid(
            "InvalidID",
            "A ResourceId is not the ID of a VPC, subnet, internet gateway, route table, security group, network ACL, volume or snapshot, or of a resource of services.catalog ec2.",
        ));
    };
    if !(8..=17).contains(&suffix.len())
        || !suffix.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
    {
        return Err(Failure::invalid(
            "InvalidVpcID.Malformed",
            "A ResourceId is not a valid vpc ID.",
        ));
    }
    Ok(id.to_owned())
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

fn load(tx: &Transaction<'_>, region: &str, id: &str) -> Result<(Network, String)> {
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
    ) -> Result<()> {
        let permission = if self.create {
            "ec2:CreateTags"
        } else {
            "ec2:DeleteTags"
        };
        for id in &self.targets {
            let arn = format!("arn:aws:ec2:{region}:000000000000:vpc/{id}");
            if policy.decision(permission, &arn) != Decision::Allowed {
                return Err(Failure::denied(
                    "UnauthorizedOperation",
                    &format!("You are not authorized to perform {permission} on {arn}."),
                ));
            }
        }
        for id in &self.targets {
            self.update(tx, region, id).map_err(|mut f| {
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
    fn update(&self, tx: &Transaction<'_>, region: &str, id: &str) -> Result<()> {
        let (mut row, prior) = load(tx, region, id)?;
        let tags = row.tags.get_or_insert_with(BTreeMap::new);
        let old = tags.clone();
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
        let n = tx.execute(
            "UPDATE aws_ec2_network_resources SET document=?
            WHERE region=? AND id=? AND kind=? AND stack_id=? AND revision=? AND document=?",
            params![next, region, id, VPC, NATIVE, row.revision, prior],
        )?;
        if n != 1 || !load(tx, region, id).is_ok_and(|(_, saved)| saved == next) {
            return Err(Failure::internal());
        }
        Ok(())
    }
}
