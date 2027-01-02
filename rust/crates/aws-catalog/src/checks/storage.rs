//! Local tape pool retention and EFS identifier preferences.
use super::{Check, Fault};
use crate::raw::Raw;

pub(super) const POOL: Check = Check {
    sites: &["storagegateway.CreateTapePool.check"],
    code: Some("InvalidGatewayRequestException"),
    run: |fields| {
        let locked = matches!(fields.get("RetentionLockType"), Some(Raw::String(kind)) if matches!(kind.as_str(), "COMPLIANCE" | "GOVERNANCE"));
        let positive = matches!(fields.get("RetentionLockTimeInDays"), Some(Raw::Number(days)) if days.parse::<i64>().is_ok_and(|n| n > 0));
        if locked != positive {
            return Err(Fault::invalid(
                "RetentionLockTimeInDays must be positive with, and only with, a COMPLIANCE or GOVERNANCE retention lock.",
            ));
        }
        Ok(())
    },
};

pub(super) const PREFERENCES: Check = Check {
    sites: &["efs.PutAccountPreferences.check"],
    code: Some("BadRequest"),
    run: |fields| {
        if !matches!(fields.get("ResourceIdType"), Some(Raw::String(kind)) if kind == "LONG_ID") {
            return Err(Fault::invalid(
                "Only LONG_ID is supported: the simulator always issues long identifiers.",
            ));
        }
        Ok(())
    },
};

fn invalid_tags(message: impl Into<String>) -> crate::value::Failure {
    gateway_error("InvalidParameters", message)
}

fn gateway_error(code: &str, message: impl Into<String>) -> crate::value::Failure {
    let mut failure = crate::attach::fault("validation", "InvalidGatewayRequestException", message);
    failure.fields.insert(
        "error".into(),
        Raw::Object(super::Fields::from([(
            "errorCode".into(),
            Raw::String(code.into()),
        )])),
    );
    failure
}

fn control(value: &Raw) -> bool {
    match value {
        Raw::String(s) => s.chars().any(char::is_control),
        Raw::Array(items) => items.iter().any(control),
        Raw::Object(fields) => fields.values().any(control),
        _ => false,
    }
}

fn check_text(input: &mut super::Fields) -> crate::attach::Checked {
    if input.values().any(control) {
        return Err(invalid_tags("Control characters are not accepted."));
    }
    Ok(())
}

pub(crate) fn add_tags(input: &mut super::Fields) -> crate::attach::Checked {
    check_text(input)?;
    let Some(Raw::Array(tags)) = input.get("Tags") else {
        return Err(invalid_tags("Tags are required."));
    };
    if tags.len() > crate::store::write::MAX_TAGS_PER_RESOURCE {
        return Err(invalid_tags("At most 50 tags can be assigned."));
    }
    let mut seen = std::collections::BTreeSet::new();
    for tag in tags {
        let Raw::Object(item) = tag else {
            return Err(invalid_tags("A tag must be an object."));
        };
        let key = crate::attach::text(item, "Key");
        if key
            .as_bytes()
            .get(..4)
            .is_some_and(|p| p.eq_ignore_ascii_case(b"aws:"))
        {
            return Err(invalid_tags("Tag keys can't start with aws:."));
        }
        if !seen.insert(key) {
            return Err(invalid_tags(format!("Tag key {key} is repeated.")));
        }
    }
    Ok(())
}

use crate::{
    attach::{self, Attachment, Hook, Input},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    store::{self, page, read},
    value::{Canonical, Failure},
};
pub(crate) const READS: &[Attachment] = &[
    (
        "storagegateway.DescribeGatewayInformation.check",
        Hook::Check(check_text),
    ),
    (
        "storagegateway.DescribeGatewayInformation.handle",
        Hook::Handle(inventory),
    ),
    ("storagegateway.ListGateways.check", Hook::Check(check_text)),
    (
        "storagegateway.ListGateways.handle",
        Hook::Handle(inventory),
    ),
    (
        "storagegateway.ListLocalDisks.check",
        Hook::Check(check_text),
    ),
    (
        "storagegateway.ListLocalDisks.handle",
        Hook::Handle(inventory),
    ),
    (
        "storagegateway.DescribeTapes.check",
        Hook::Check(check_text),
    ),
    (
        "storagegateway.DescribeTapes.handle",
        Hook::Handle(inventory),
    ),
    ("storagegateway.ListTapes.check", Hook::Check(check_text)),
    ("storagegateway.ListTapes.handle", Hook::Handle(inventory)),
    ("storagegateway.ListVolumes.check", Hook::Check(check_text)),
    ("storagegateway.ListVolumes.handle", Hook::Handle(inventory)),
    (
        "storagegateway.ListFileShares.check",
        Hook::Check(check_text),
    ),
    (
        "storagegateway.ListFileShares.handle",
        Hook::Handle(inventory),
    ),
];

fn gateway(q: &Lookup, arn: &str) -> Result<store::Row> {
    let row = match read::find_arn(q.db, "storagegateway", arn) {
        Ok(r) if r.region == q.call.region && r.kind == "gateway" => r,
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(gateway_error(
                "GatewayNotFound",
                format!("The gateway {arn} was not found."),
            )
            .into());
        }
        Err(e) => return Err(e.into()),
    };
    if q.call.name != "DescribeGatewayInformation"
        && attach::text(&row.document, "GatewayState") == "SHUTDOWN"
    {
        return Err(gateway_error(
            "GatewayNotConnected",
            format!("The gateway {arn} is shut down; start it with StartGateway first."),
        )
        .into());
    }
    Ok(row)
}

fn inventory(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let arn = attach::text(q.input, "GatewayARN");
    let name = q.call.name;
    let scoped = matches!(
        name,
        "DescribeGatewayInformation" | "ListLocalDisks" | "DescribeTapes"
    );
    q.auth.authorize(if scoped { arn } else { "*" })?;
    if scoped || q.input.contains_key("GatewayARN") {
        let mut gw = gateway(q, arn)?;
        if name == "DescribeGatewayInformation" {
            let tags = gw
                .tags
                .into_iter()
                .map(|(k, v)| {
                    Raw::Object(Fields::from([
                        ("Key".into(), Raw::String(k)),
                        ("Value".into(), Raw::String(v)),
                    ]))
                })
                .collect();
            gw.document.insert("Tags".into(), Raw::Array(tags));
            return attach::output(q, gw.document);
        }
        if name == "ListLocalDisks" {
            let disks = gw
                .document
                .remove("Disks")
                .unwrap_or_else(|| Raw::Array(vec![]));
            return attach::output(
                q,
                Fields::from([
                    ("GatewayARN".into(), Raw::String(gw.arn)),
                    ("Disks".into(), disks),
                ]),
            );
        }
        let kind = attach::text(&gw.document, "GatewayType");
        if !matches!(
            (name, kind),
            ("DescribeTapes", "VTL")
                | ("ListVolumes", "CACHED" | "STORED")
                | ("ListFileShares", "FILE_S3")
        ) {
            return Err(gateway_error(
                "NotSupported",
                format!("This operation is not supported by a {kind} gateway."),
            )
            .into());
        }
    }
    let (kind, member) = match name {
        "ListGateways" => ("gateway", "Gateways"),
        "DescribeTapes" => ("tape", "Tapes"),
        "ListTapes" => ("tape", "TapeInfos"),
        "ListVolumes" => ("volume", "VolumeInfos"),
        "ListFileShares" => ("fileShare", "FileShareInfoList"),
        _ => return Err(attach::internal().into()),
    };
    let mut rows = if arn.is_empty() {
        read::list_region(q.db, "storagegateway", &q.call.region, kind)?
    } else {
        read::list(q.db, "storagegateway", &q.call.region, kind, arn)?
    };
    let mut scope = arn.to_owned();
    if let Some(Raw::Array(wanted)) = q.input.get("TapeARNs") {
        rows.retain(|r| {
            wanted
                .iter()
                .any(|v| matches!(v,Raw::String(s) if s==&r.arn))
        });
        scope = store::fingerprint(input, &["Marker", "Limit"]).map_err(Failure::from)?;
    }
    rows.sort_by(|a, b| a.arn.cmp(&b.arn));
    let prefix = page::digest(name, &q.call.region, &scope);
    if let Some(Raw::String(marker)) = q.input.get("Marker") {
        let invalid = || invalid_tags("The marker is not valid for this request.");
        let tail = marker
            .strip_prefix(&prefix)
            .filter(|s| !s.is_empty() && s.len() % 2 == 0 && s.is_ascii())
            .ok_or_else(invalid)?;
        let after = (0..tail.len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&tail[i..i + 2], 16).map_err(|_| invalid()))
            .collect::<std::result::Result<Vec<_>, _>>()?;
        rows.retain(|r| r.arn.as_bytes() > after.as_slice());
    }
    let limit = match input.get("Limit") {
        Some(Canonical::Integer(n)) => (*n).clamp(1, 100) as usize,
        _ => 100,
    };
    let mut out = Fields::new();
    if rows.len() > limit {
        let suffix: String = rows[limit - 1]
            .arn
            .bytes()
            .map(|v| format!("{v:02x}"))
            .collect();
        let token = if name == "ListFileShares" {
            "NextMarker"
        } else {
            "Marker"
        };
        out.insert(token.into(), Raw::String(prefix + &suffix));
        rows.truncate(limit);
    }
    // These two lists repeat what the request named.
    let repeated = match name {
        "ListVolumes" => "GatewayARN",
        "ListFileShares" => "Marker",
        _ => "",
    };
    if let Some(given) = q.input.get(repeated) {
        out.insert(repeated.into(), given.clone());
    }
    out.insert(
        member.into(),
        Raw::Array(rows.into_iter().map(|r| Raw::Object(r.document)).collect()),
    );
    attach::output(q, out)
}

pub(crate) const EFS_TAGS: &[Attachment] = &[
    ("efs.TagResource.handle", Hook::Handle(efs_tags)),
    ("efs.UntagResource.handle", Hook::Handle(efs_tags)),
    ("efs.ListTagsForResource.handle", Hook::Handle(efs_tags)),
];

fn efs_bad(message: impl Into<String>) -> Failure {
    attach::fault("validation", "BadRequest", message)
}

fn efs_tags(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let name = q.call.name;
    let id = attach::text(q.input, "ResourceId");
    let (kind, path, code, what) = if id.starts_with("fsap-") || id.contains(":access-point/") {
        (
            "accessPoint",
            "access-point",
            "AccessPointNotFound",
            "Access point",
        )
    } else {
        (
            "fileSystem",
            "file-system",
            "FileSystemNotFound",
            "File system",
        )
    };
    let region = &q.call.region;
    let prefix = format!(
        "arn:aws:elasticfilesystem:{region}:{}:{path}/",
        q.env.account
    );
    let arn = if id.starts_with("arn:") {
        id.to_owned()
    } else {
        format!("{prefix}{id}")
    };
    let invalid = || efs_bad("The NextToken does not belong to this request.");
    let after = match q.input.get("NextToken") {
        Some(Raw::String(token)) => {
            page::page_after(token, name, region, id).ok_or_else(invalid)? as usize
        }
        _ => 0,
    };
    let mut add = std::collections::BTreeMap::new();
    if let Some(Raw::Array(tags)) = q.input.get("Tags") {
        static KEY: std::sync::LazyLock<regex::Regex> = std::sync::LazyLock::new(|| {
            regex::Regex::new(r"^[\p{L}\p{Z}\p{N}_.:/=+\-@]+$").expect("EFS tag key")
        });
        for tag in tags {
            let Raw::Object(fields) = tag else {
                return Err(efs_bad("A tag must be an object.").into());
            };
            let key = attach::text(fields, "Key");
            if !KEY.is_match(key) {
                return Err(efs_bad(format!(
                    "Tag key {key:?} contains characters that are not allowed."
                ))
                .into());
            }
            if key.get(..4).is_some_and(|s| s.eq_ignore_ascii_case("aws:")) {
                return Err(efs_bad("Tag keys must not start with aws:.").into());
            }
            if add
                .insert(key.to_owned(), attach::text(fields, "Value").to_owned())
                .is_some()
            {
                return Err(efs_bad(format!("Tag key {key:?} is given more than once.")).into());
            }
        }
    }
    let limit = || efs_bad("A resource can have at most 50 tags.");
    if add.len() > 50 {
        return Err(limit().into());
    }
    q.auth.authorize(&arn)?;
    let missing = || {
        attach::fault(
            "notfound",
            code,
            format!(
                "{what} '{}' does not exist.",
                arn.strip_prefix(&prefix).unwrap_or(id)
            ),
        )
    };
    let local = arn.strip_prefix(&prefix).ok_or_else(missing)?;
    let find = |db: &rusqlite::Connection| -> Result<store::Row> {
        match read::find_arn(db, "efs", &arn) {
            Ok(r) if r.region == *region && r.kind == kind && r.id == local => Ok(r),
            Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
                Err(missing().into())
            }
            Err(e) => Err(e.into()),
        }
    };
    let before = find(q.db)?;
    if name == "ListTagsForResource" {
        let size = match input.get("MaxResults") {
            Some(Canonical::Integer(n)) => (*n).clamp(1, 100) as usize,
            _ => 100,
        };
        if after > before.tags.len() {
            return Err(invalid().into());
        }
        let mut out = Fields::new();
        if after + size < before.tags.len() {
            out.insert(
                "NextToken".into(),
                Raw::String(page::page_token(name, region, id, (after + size) as i64)),
            );
        }
        let tags = before
            .tags
            .into_iter()
            .skip(after)
            .take(size)
            .map(|(k, v)| {
                Raw::Object(Fields::from([
                    ("Key".into(), Raw::String(k)),
                    ("Value".into(), Raw::String(v)),
                ]))
            })
            .collect();
        out.insert("Tags".into(), Raw::Array(tags));
        return Ok(out);
    }
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let mut row = find(&tx)?;
    if row.seq != before.seq {
        return Err(missing().into());
    }
    row.tags.extend(add);
    if let Some(Raw::Array(keys)) = q.input.get("TagKeys") {
        for key in keys {
            if let Raw::String(k) = key {
                row.tags.remove(k);
            }
        }
    }
    if row.tags.len() > 50 {
        return Err(limit().into());
    }
    store::write::update_row(&tx, &row)?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

pub(crate) fn unused_pool(
    _: &mut Lookup,
    tx: &rusqlite::Transaction,
    pool: &mut store::Row,
) -> Result<()> {
    let tapes = read::list_region(tx, &pool.service, &pool.region, "tape")?;
    if tapes
        .iter()
        .any(|tape| attach::text(&tape.document, "PoolId") == pool.id)
    {
        return Err(attach::refuse(
            "InvalidGatewayRequestException",
            "A custom tape pool can only be deleted when no tape is in the pool.",
        )
        .into());
    }
    Ok(())
}

pub(crate) const CACHE: &[Attachment] = &[
    ("storagegateway.AddCache.check", Hook::Check(check_text)),
    ("storagegateway.AddCache.handle", Hook::Handle(add_cache)),
];

// Only the appliance's catalog document changes. The identifiers are opaque
// strings from ListLocalDisks and never name devices on the host.
fn add_cache(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let arn = attach::text(q.input, "GatewayARN");
    q.auth.authorize(arn)?;
    let mut gw = gateway(q, arn)?;
    if attach::text(&gw.document, "GatewayState") != "RUNNING" {
        return Err(gateway_error(
            "GatewayNotConnected",
            format!("The gateway {arn} is not running."),
        )
        .into());
    }
    let kind = attach::text(&gw.document, "GatewayType");
    if !matches!(kind, "CACHED" | "VTL" | "FILE_S3") {
        return Err(gateway_error(
            "NotSupported",
            format!("This operation is not supported by a {kind} gateway."),
        )
        .into());
    }
    let Some(Raw::Array(ids)) = q.input.get("DiskIds") else {
        return Err(invalid_tags("DiskIds are required.").into());
    };
    if ids.is_empty() {
        return Err(invalid_tags("DiskIds must name at least one disk.").into());
    }
    let disks = gw.document.get_mut("Disks");
    let disks = match disks {
        Some(Raw::Array(items)) => items.as_mut_slice(),
        _ => &mut [],
    };
    let mut chosen = std::collections::BTreeSet::new();
    for id in ids {
        let Raw::String(id) = id else {
            return Err(invalid_tags("A disk ID must be a string.").into());
        };
        if !chosen.insert(id) {
            return Err(invalid_tags(format!("Disk {id} is named twice.")).into());
        }
        let disk = disks
            .iter_mut()
            .find_map(|item| match item {
                Raw::Object(fields) if !id.is_empty() && attach::text(fields, "DiskId") == id => {
                    Some(fields)
                }
                _ => None,
            })
            .ok_or_else(|| {
                gateway_error(
                    "DiskDoesNotExist",
                    format!("Disk {id} is not a local disk of the gateway."),
                )
            })?;
        if disk.contains_key("DiskAllocationType") {
            return Err(gateway_error(
                "DiskAlreadyAllocated",
                format!("Disk {id} is already allocated."),
            )
            .into());
        }
        disk.insert(
            "DiskAllocationType".into(),
            Raw::String("CACHE_STORAGE".into()),
        );
    }
    // The sequence and generation guard the whole batch against stale writes.
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    store::write::update_row(&tx, &gw)?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(Fields::from([("GatewayARN".into(), Raw::String(gw.arn))]))
}
