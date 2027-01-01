use super::{Fields, Filter, Result};
use crate::{
    ebs::{self, Snapshot, Volume},
    ec2::xml::escape,
};
use std::fmt::Write;

pub(super) trait Item {
    fn seq(&self) -> i64;
    fn id(&self) -> &str;
    fn tags(&self) -> &Fields;
    fn field(&self, key: &str) -> Option<&str>;
    fn size(&self) -> i64;
    fn xml(&self) -> Result<String>;
    fn selected(&self, f: &Filter) -> bool {
        let key = &f.name;
        if let Some(tag) = key.strip_prefix("tag:") {
            return self.tags().get(tag).is_some_and(|s| f.test(s));
        }
        match key.as_str() {
            "tag-key" => self.tags().keys().any(|s| f.test(s)),
            "size" | "volume-size" => f.test(&self.size().to_string()),
            "encrypted" => f.test("false"),
            _ => self.field(key).is_some_and(|s| f.test(s)),
        }
    }
}
impl Item for Volume {
    fn seq(&self) -> i64 {
        self.seq
    }
    fn id(&self) -> &str {
        &self.id
    }
    fn tags(&self) -> &Fields {
        &self.tags
    }
    fn size(&self) -> i64 {
        self.size_gib
    }
    fn xml(&self) -> Result<String> {
        volume(self)
    }
    fn field(&self, key: &str) -> Option<&str> {
        Some(match key {
            "availability-zone" => &self.zone,
            "snapshot-id" => &self.snapshot_id,
            "status" => "available",
            "volume-id" => &self.id,
            "volume-type" => &self.kind,
            _ => return None,
        })
    }
}
impl Item for Snapshot {
    fn seq(&self) -> i64 {
        self.seq
    }
    fn id(&self) -> &str {
        &self.id
    }
    fn tags(&self) -> &Fields {
        &self.tags
    }
    fn size(&self) -> i64 {
        self.size_gib
    }
    fn xml(&self) -> Result<String> {
        snapshot(self)
    }
    fn field(&self, key: &str) -> Option<&str> {
        Some(match key {
            "description" => &self.description,
            "owner-id" => "000000000000",
            "snapshot-id" => &self.id,
            "status" => &self.state,
            "storage-tier" => &self.storage_tier,
            "volume-id" => &self.volume_id,
            _ => return None,
        })
    }
}
pub(super) fn tags(tags: &Fields) -> String {
    let mut s = String::from("<tagSet>");
    for (k, v) in tags {
        let _ = write!(
            s,
            "<item><key>{}</key><value>{}</value></item>",
            escape(k),
            escape(v)
        );
    }
    s.push_str("</tagSet>");
    s
}
fn optional(key: &str, v: &str) -> String {
    if v.is_empty() {
        String::new()
    } else {
        format!("<{key}>{}</{key}>", escape(v))
    }
}
fn nonzero(key: &str, n: i64) -> String {
    if n == 0 {
        String::new()
    } else {
        format!("<{key}>{n}</{key}>")
    }
}
pub(super) fn volume(v: &Volume) -> Result<String> {
    Ok(format!(
        concat!(
            "<volumeId>{}</volumeId><size>{}</size><snapshotId>{}</snapshotId>{}",
            "<availabilityZone>{}</availabilityZone><status>available</status><createTime>{}</createTime>",
            "<attachmentSet></attachmentSet>{}<volumeType>{}</volumeType>{}{}",
            "<encrypted>false</encrypted><multiAttachEnabled>false</multiAttachEnabled>"
        ),
        escape(&v.id),
        v.size_gib,
        escape(&v.snapshot_id),
        optional("sourceVolumeId", &v.source_volume_id),
        escape(&v.zone),
        ebs::ec2_time(&v.created)?,
        tags(&v.tags),
        escape(&v.kind),
        nonzero("iops", v.performance_iops()),
        nonzero("throughput", v.throughput)
    ))
}
pub(super) fn snapshot(s: &Snapshot) -> Result<String> {
    let msg = if s.state == "error" {
        "No block was written and the snapshot was not completed within the Timeout of StartSnapshot."
    } else {
        ""
    };
    let done = if s.state == "completed" {
        format!(
            "<completionTime>{}</completionTime><progress>100%</progress>",
            ebs::ec2_time(&s.completed)?
        )
    } else {
        String::new()
    };
    let expiry = if s.restore_expiry.is_empty() {
        String::new()
    } else {
        ebs::ec2_time(&s.restore_expiry)?
    };
    Ok(format!(
        concat!(
            "<snapshotId>{}</snapshotId><volumeId>{}</volumeId><status>{}</status>{}",
            "<startTime>{}</startTime>{}<ownerId>000000000000</ownerId><volumeSize>{}</volumeSize>",
            "<description>{}</description><encrypted>false</encrypted><storageTier>{}</storageTier>{}",
            "<fullSnapshotSizeInBytes>{}</fullSnapshotSizeInBytes>{}{}"
        ),
        escape(&s.id),
        escape(&s.volume_id),
        escape(&s.state),
        optional("statusMessage", msg),
        ebs::ec2_time(&s.started)?,
        done,
        s.size_gib,
        escape(&s.description),
        escape(&s.storage_tier),
        optional("restoreExpiryTime", &expiry),
        s.blocks * ebs::BLOCK_BYTES,
        optional("transferType", if s.copied { "standard" } else { "" }),
        tags(&s.tags)
    ))
}
pub(super) fn modification(before: &Volume, after: &Volume, now: i64) -> Result<String> {
    let stamp = ebs::ec2_time(&ebs::stamp(now)?)?;
    let fields = |v: &Volume, prefix: &str| {
        format!(
            "<{prefix}Size>{}</{prefix}Size>{}<{prefix}VolumeType>{}</{prefix}VolumeType>{}",
            v.size_gib,
            nonzero(&format!("{prefix}Iops"), v.performance_iops()),
            escape(&v.kind),
            nonzero(&format!("{prefix}Throughput"), v.throughput)
        )
    };
    Ok(format!(
        "<volumeModification><volumeId>{}</volumeId><modificationState>completed</modificationState>{}{}<progress>100</progress><startTime>{stamp}</startTime><endTime>{stamp}</endTime></volumeModification><tagSet></tagSet>",
        escape(&after.id),
        fields(after, "target"),
        fields(before, "original")
    ))
}
