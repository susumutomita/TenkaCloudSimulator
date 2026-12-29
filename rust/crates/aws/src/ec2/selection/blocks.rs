//! EC2 Query validation, authorization and listing for EBS resources.
use super::{BTreeMap, Failure, Filter, Result, filters, hex, index, invalid};
use crate::{ebs, ec2::tags};
use rusqlite::Transaction;
use tenka_sim_core::{
    Host,
    policy::{Decision, Snapshot},
};
mod wire;
type Fields = BTreeMap<String, String>;
pub(in crate::ec2) struct Query {
    kind: &'static str,
    id: String,
    fields: Fields,
    size: i64,
    iops: i64,
    rate: i64,
    tags: Fields,
    owners: Vec<String>,
    ids: Vec<String>,
    filters: Vec<Filter>,
    limit: usize,
    dry: bool,
}
pub(in crate::ec2) fn parameters(action: &str) -> Option<&'static [&'static str]> {
    Some(match action {
        "CreateVolume" => &[
            "AvailabilityZone",
            "ClientToken",
            "Encrypted",
            "Iops",
            "MultiAttachEnabled",
            "Size",
            "SnapshotId",
            "Throughput",
            "VolumeType",
        ],
        "DescribeVolumes" | "DescribeSnapshots" => &["MaxResults", "NextToken"],
        "ModifyVolume" => &["Iops", "Size", "Throughput", "VolumeId", "VolumeType"],
        "DeleteVolume" => &["VolumeId"],
        "CreateSnapshot" => &["Description", "VolumeId"],
        "CopySnapshot" => &[
            "Description",
            "DestinationRegion",
            "Encrypted",
            "PresignedUrl",
            "SourceRegion",
            "SourceSnapshotId",
        ],
        "DeleteSnapshot" => &["SnapshotId"],
        _ => return None,
    })
}
pub(in crate::ec2) fn valid(id: &str, snapshot: bool) -> bool {
    id.strip_prefix(if snapshot { "snap-" } else { "vol-" })
        .is_some_and(|s| matches!(s.len(), 8 | 17) && hex(s))
}
fn check_id(id: &str, snapshot: bool) -> Result<()> {
    if valid(id, snapshot) {
        Ok(())
    } else if snapshot {
        Err(Failure::invalid(
            "InvalidSnapshotID.Malformed",
            "A snapshot ID must be a snap- ID.",
        ))
    } else {
        Err(Failure::invalid(
            "InvalidVolumeID.Malformed",
            "A volume ID must be a vol- ID.",
        ))
    }
}
fn number(fields: &Fields, k: &str) -> Result<i64> {
    let Some(v) = fields.get(k) else { return Ok(0) };
    v.parse::<i32>()
        .ok()
        .filter(|n| *n > 0)
        .map(i64::from)
        .ok_or_else(|| invalid(&format!("{k} must be a positive integer.")))
}
fn get<'a>(fields: &'a Fields, key: &str) -> &'a str {
    fields.get(key).map_or("", String::as_str)
}
fn list(name: &str, map: BTreeMap<usize, String>) -> Result<Vec<String>> {
    if map.keys().copied().ne(1..=map.len()) {
        return Err(invalid(&format!(
            "{name} must be numbered from 1 without gaps."
        )));
    }
    Ok(map.into_values().collect())
}
pub(in crate::ec2) fn parse(
    action: &str,
    allowed: &[&str],
    input: &BTreeMap<String, Vec<String>>,
    raw: &[u8],
) -> Result<Query> {
    let volume = action.contains("Volume");
    let kind = if volume { "volume" } else { "snapshot" };
    let member = if volume { "VolumeId" } else { "SnapshotId" };
    let listing = action.starts_with("Describe");
    let creates = action.starts_with("Create") || action == "CopySnapshot";
    let mut fields = Fields::new();
    let mut dry = false;
    let mut ids = BTreeMap::new();
    let mut owners = BTreeMap::new();
    let mut members = filters::Members::default();
    let mut typed = false;
    let mut labels = BTreeMap::<usize, Fields>::new();
    let bytes = crate::ec2::input::values_with_prefix(raw, "");
    for (key, values) in input {
        let [value] = values.as_slice() else {
            return Err(invalid(&format!("Parameter {key} must be sent once.")));
        };
        if !tags::xml(value)
            || bytes
                .get(key)
                .is_some_and(|v| std::str::from_utf8(v).is_err())
        {
            return Err(invalid(&format!("Parameter {key} must be valid XML text.")));
        }
        let unsupported = || {
            Failure::invalid(
                "UnsupportedOperation",
                &format!("Parameter {key} is not supported by local {action}."),
            )
        };
        match key.as_str() {
            "Version" | "Action" => (),
            "DryRun" => {
                dry = value
                    .parse()
                    .map_err(|_| invalid("DryRun must be true or false."))?
            }
            k if allowed.contains(&k) => {
                fields.insert(key.clone(), value.clone());
            }
            "TagSpecification.1.ResourceType" if creates => {
                if value != kind {
                    return Err(invalid(&format!(
                        "TagSpecification.1.ResourceType must be {kind}."
                    )));
                }
                typed = true;
            }
            k if creates && k.starts_with("TagSpecification.1.Tag.") => {
                let (n, part) = k["TagSpecification.1.Tag.".len()..]
                    .split_once('.')
                    .ok_or_else(unsupported)?;
                if !matches!(part, "Key" | "Value") {
                    return Err(unsupported());
                }
                labels
                    .entry(index(n, 3).ok_or_else(unsupported)?)
                    .or_default()
                    .insert(part.into(), value.clone());
            }
            k if listing => {
                if members.take(k, value) {
                    continue;
                }
                let (name, n) = k.split_once('.').ok_or_else(unsupported)?;
                let map = if name == member {
                    &mut ids
                } else if !volume && name == "Owner" {
                    &mut owners
                } else {
                    return Err(unsupported());
                };
                map.insert(index(n, 2).ok_or_else(unsupported)?, value.clone());
            }
            _ => return Err(unsupported()),
        }
    }
    let size = number(&fields, "Size")?;
    let iops = number(&fields, "Iops")?;
    let rate = number(&fields, "Throughput")?;
    for key in ["Encrypted", "MultiAttachEnabled"] {
        if fields.get(key).is_some_and(|v| v != "false") {
            return Err(Failure::invalid(
                "UnsupportedOperation",
                &format!(
                    "{key} is supported only as false: local blocks are stored unencrypted and no instance can attach a volume."
                ),
            ));
        }
    }
    let required: &[&str] = match action {
        "CreateVolume" => &["AvailabilityZone"],
        "ModifyVolume" | "DeleteVolume" | "CreateSnapshot" => &["VolumeId"],
        "CopySnapshot" => &["SourceRegion", "SourceSnapshotId"],
        "DeleteSnapshot" => &["SnapshotId"],
        _ => &[],
    };
    for key in required {
        if get(&fields, key).is_empty() {
            return Err(Failure::invalid(
                "MissingParameter",
                &format!("The request must contain the parameter {key}."),
            ));
        }
    }
    for key in ["VolumeId", "SnapshotId", "SourceSnapshotId"] {
        let value = get(&fields, key);
        if !value.is_empty() {
            check_id(value, key != "VolumeId")?;
        }
    }
    let source = get(&fields, "SourceRegion");
    if !source.is_empty() && !tenka_sim_rules::aws::REGIONS.contains(&source) {
        return Err(invalid("SourceRegion is not a supported Region."));
    }
    if get(&fields, "Description").len() > 255 || get(&fields, "ClientToken").len() > 64 {
        return Err(invalid(
            "Description has up to 255 bytes and ClientToken up to 64.",
        ));
    }
    if action == "ModifyVolume"
        && size == 0
        && iops == 0
        && rate == 0
        && get(&fields, "VolumeType").is_empty()
    {
        return Err(Failure::invalid(
            "MissingParameter",
            "Specify Size, VolumeType, Iops or Throughput.",
        ));
    }
    let ids = list(member, ids)?;
    for id in &ids {
        check_id(id, !volume)?;
    }
    let owners = list("Owner", owners)?;
    let mut limit = 100;
    if let Some(raw) = fields.get("MaxResults") {
        limit = index(raw, 4)
            .filter(|n| (5..=1000).contains(n))
            .ok_or_else(|| {
                Failure::invalid(
                    "InvalidMaxResults",
                    "MaxResults must be an integer from 5 to 1000.",
                )
            })?
            .min(limit);
    }
    if !ids.is_empty()
        && (fields.contains_key("MaxResults") || !get(&fields, "NextToken").is_empty())
    {
        return Err(Failure::invalid(
            "InvalidParameterCombination",
            "Resource IDs cannot be combined with MaxResults or NextToken.",
        ));
    }
    if (!labels.is_empty() && !typed) || labels.keys().copied().ne(1..=labels.len()) {
        return Err(invalid(
            "Tags need a ResourceType and must be numbered from 1 without gaps.",
        ));
    }
    let mut tags = Fields::new();
    for label in labels.values() {
        let k = get(label, "Key");
        let v = get(label, "Value");
        if !tags::pair(k, v) || tags.insert(k.into(), v.into()).is_some() || tags.len() > 50 {
            return Err(invalid(
                "Tags allow up to 50 unique keys of 1-128 bytes, values up to 256 bytes, and no aws: prefix.",
            ));
        }
    }
    let names: &[&str] = if volume {
        &[
            "availability-zone",
            "encrypted",
            "size",
            "snapshot-id",
            "status",
            "volume-id",
            "volume-type",
        ]
    } else {
        &[
            "description",
            "encrypted",
            "owner-id",
            "snapshot-id",
            "status",
            "storage-tier",
            "volume-id",
            "volume-size",
        ]
    };
    let filters = members.parse(names, &[])?;
    Ok(Query {
        kind,
        id: get(&fields, member).into(),
        fields,
        size,
        iops,
        rate,
        tags,
        owners,
        ids,
        filters,
        limit,
        dry,
    })
}

impl From<ebs::Error> for Failure {
    fn from(e: ebs::Error) -> Self {
        if e.0 == "InternalError" {
            Self::block_store()
        } else {
            Self::invalid(e.0, &e.1)
        }
    }
}

impl Query {
    pub(in crate::ec2) fn run(
        self,
        action: &str,
        region: &str,
        tx: &Transaction<'_>,
        host: &dyn Host,
        policy: &Snapshot,
    ) -> Result<String> {
        let f = |k| get(&self.fields, k);
        let grant = |op: &str, r: &str, kind: &str, id: &str, exact: bool| {
            let resource = if kind.is_empty() {
                "*".into()
            } else {
                crate::ec2::resource_arn(r, kind, id)
            };
            let permission = format!("ec2:{op}");
            if policy.decision(&permission, &resource) == Decision::Allowed {
                return Ok(());
            }
            let message = if exact {
                format!("You are not authorized to create this {kind}.")
            } else {
                format!("You are not authorized to perform {permission} on {resource}.")
            };
            Err(Failure::denied("UnauthorizedOperation", &message))
        };
        let created = |id: &str, exact: bool| {
            grant(action, region, self.kind, id, exact)?;
            if !self.tags.is_empty() {
                grant("CreateTags", region, self.kind, id, exact)?;
            }
            Ok::<_, Failure>(())
        };
        let id = if action.starts_with("Describe") {
            grant(action, region, "", "", false)?;
            String::new()
        } else if !self.id.is_empty() {
            grant(action, region, self.kind, &self.id, false)?;
            self.id.clone()
        } else {
            created("*", false)?;
            for (key, kind, r) in [
                ("VolumeId", "volume", region),
                ("SnapshotId", "snapshot", region),
                ("SourceSnapshotId", "snapshot", f("SourceRegion")),
            ] {
                if !f(key).is_empty() {
                    grant(action, r, kind, f(key), false)?;
                }
            }
            let id = ebs::new_id(host, self.kind)?;
            created(&id, true)?;
            id
        };
        let zone = f("AvailabilityZone");
        if action == "CreateVolume" && !matches!(zone.strip_prefix(region), Some("a" | "b" | "c")) {
            return Err(Failure::invalid(
                "InvalidZone.NotFound",
                &format!("The zone '{zone}' does not exist."),
            ));
        }
        if !f("DestinationRegion").is_empty() && f("DestinationRegion") != region {
            return Err(invalid(
                "DestinationRegion must be the Region the request is sent to.",
            ));
        }
        if self.dry {
            return Err(Failure {
                status: 412,
                ..Failure::invalid(
                    "DryRunOperation",
                    "The local request is authorized; no operation was performed.",
                )
            });
        }
        let now = host.unix_millis();
        match action {
            "CreateVolume" => wire::volume(&ebs::create_volume(
                tx,
                now,
                ebs::Volume {
                    id,
                    region: region.into(),
                    zone: zone.into(),
                    kind: f("VolumeType").into(),
                    size_gib: self.size,
                    iops: self.iops,
                    throughput: self.rate,
                    snapshot_id: f("SnapshotId").into(),
                    tags: self.tags,
                    ..Default::default()
                },
                f("ClientToken"),
            )?),
            "ModifyVolume" => {
                let (before, after) = ebs::modify_volume(
                    tx,
                    now,
                    region,
                    &id,
                    ebs::Change {
                        size_gib: self.size,
                        iops: self.iops,
                        throughput: self.rate,
                        kind: f("VolumeType").into(),
                    },
                )?;
                wire::modification(&before, &after, now)
            }
            "DeleteVolume" | "DeleteSnapshot" => {
                ebs::delete(tx, now, self.kind, region, &id)?;
                Ok("<tagSet></tagSet><return>true</return>".into())
            }
            "CreateSnapshot" | "CopySnapshot" => {
                let s = ebs::Snapshot {
                    id,
                    region: region.into(),
                    volume_id: f("VolumeId").into(),
                    description: f("Description").into(),
                    tags: self.tags,
                    ..Default::default()
                };
                if action == "CreateSnapshot" {
                    wire::snapshot(&ebs::snapshot_volume(tx, now, s)?)
                } else {
                    let copy =
                        ebs::copy_snapshot(tx, now, s, f("SourceRegion"), f("SourceSnapshotId"))?;
                    Ok(format!(
                        "<snapshotId>{}</snapshotId>{}",
                        crate::ec2::xml::escape(&copy.id),
                        wire::tags(&copy.tags)
                    ))
                }
            }
            "DescribeVolumes" => self.page(action, region, now, ebs::volumes(tx, region)?),
            "DescribeSnapshots" => {
                let mut all = ebs::snapshots(tx, region, now)?;
                if !self.owners.is_empty()
                    && !self
                        .owners
                        .iter()
                        .any(|s| matches!(s.as_str(), "self" | "000000000000"))
                {
                    all.clear();
                }
                self.page(action, region, now, all)
            }
            _ => Err(Failure::internal()),
        }
    }
    fn page<T: wire::Item>(
        &self,
        action: &str,
        region: &str,
        now: i64,
        items: Vec<T>,
    ) -> Result<String> {
        for id in &self.ids {
            if !items.iter().any(|item| item.id() == id) {
                let code = if self.kind == "volume" {
                    "InvalidVolume.NotFound"
                } else {
                    "InvalidSnapshot.NotFound"
                };
                return Err(Failure::invalid(
                    code,
                    &format!("The {} '{id}' does not exist.", self.kind),
                ));
            }
        }
        let now = now.div_euclid(1000);
        let mut scope = vec![action, region];
        scope.extend(self.owners.iter().map(String::as_str));
        for f in &self.filters {
            scope.extend(["filter", &f.name]);
            scope.extend(f.values.iter().map(String::as_str));
        }
        let scope = crate::parameters::wire::encode(&scope);
        let after = super::position(&scope, get(&self.fields, "NextToken"), now)?;
        let mut body = format!("<{}Set>", self.kind);
        let mut count = 0;
        let mut last = 0;
        let mut next = String::new();
        for item in items {
            if item.seq() <= after
                || (!self.ids.is_empty() && !self.ids.iter().any(|v| v == item.id()))
                || !self.filters.iter().all(|f| item.selected(f))
            {
                continue;
            }
            if count == self.limit {
                next = super::cursor(&scope, last, now + 3600);
                break;
            }
            body.push_str("<item>");
            body.push_str(&item.xml()?);
            body.push_str("</item>");
            last = item.seq();
            count += 1;
        }
        body.push_str(&format!("</{}Set><tagSet></tagSet>", self.kind));
        if !next.is_empty() {
            body.push_str(&format!("<nextToken>{next}</nextToken>"))
        }
        Ok(body)
    }
}

#[cfg(test)]
mod tests;
