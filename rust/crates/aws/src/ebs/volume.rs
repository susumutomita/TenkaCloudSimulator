use super::*;
#[derive(Clone, Debug, Default)]
pub(crate) struct Change {
    pub size_gib: i64,
    pub iops: i64,
    pub throughput: i64,
    pub kind: String,
}
fn invalid(message: String) -> Error {
    Error("InvalidParameterValue", message)
}
impl Volume {
    pub(crate) fn performance_iops(&self) -> i64 {
        if self.kind == "gp2" {
            self.size_gib.saturating_mul(3).clamp(100, 16000)
        } else {
            self.iops
        }
    }
    fn settle(&mut self) -> Result<()> {
        let k = self.kind.as_str();
        let (low, high, min_iops, max_iops, per_gib) = match k {
            "standard" => (1, 1024, 0, 0, 0),
            "gp2" => (1, 16384, 0, 0, 0),
            "gp3" => (1, 65536, 3000, 80000, 500),
            "io1" => (4, 16384, 100, 64000, 50),
            "io2" => (4, 65536, 100, 256000, 1000),
            "st1" | "sc1" => (125, 16384, 0, 0, 0),
            _ => {
                return Err(Error(
                    "UnknownVolumeType",
                    "The volume type must be one of gp2, gp3, io1, io2, sc1, st1 and standard."
                        .into(),
                ));
            }
        };
        let size = self.size_gib;
        if !(low..=high).contains(&size) {
            return Err(invalid(format!(
                "A {k} volume has a size of {low} to {high} GiB."
            )));
        }
        if max_iops == 0 && self.iops != 0 {
            return Err(Error(
                "InvalidParameterCombination",
                format!("Iops is not supported for {k} volumes."),
            ));
        }
        if k != "gp3" && self.throughput != 0 {
            return Err(Error(
                "InvalidParameterCombination",
                format!("Throughput is not supported for {k} volumes."),
            ));
        }
        if max_iops == 0 {
            return Ok(());
        }
        let baseline = if k == "gp3" { 3000 } else { 0 };
        if self.iops == 0 {
            self.iops = baseline;
        }
        if self.iops == 0 {
            return Err(Error(
                "MissingParameter",
                format!("Iops is required for {k} volumes."),
            ));
        }
        let ceiling = std::cmp::min(max_iops, per_gib * size).max(baseline);
        if !(min_iops..=ceiling).contains(&self.iops) {
            return Err(invalid(format!(
                "A {k} volume of {size} GiB provisions {min_iops} to {ceiling} IOPS."
            )));
        }
        if k == "gp3" {
            if self.throughput == 0 {
                self.throughput = 125;
            }
            if !(125..=2000).contains(&self.throughput) || self.throughput * 4 > self.iops {
                return Err(invalid(
                    "Throughput is 125 to 2000 MiB/s and at most 0.25 MiB/s per provisioned IOPS."
                        .into(),
                ));
            }
        }
        Ok(())
    }
}

pub(crate) fn create_volume(
    tx: &Transaction<'_>,
    now: i64,
    mut v: Volume,
    token: &str,
) -> Result<Volume> {
    // The digest includes caller input before defaults and excludes the new ID.
    let digest = crate::sdk::digest_text(encode(&v).as_bytes());
    if !token.is_empty() {
        let existing:Option<(String,String)>=tx.query_row("SELECT id,request FROM aws_ebs_resources WHERE kind='volume' AND region=? AND token=?",params![v.region,token],|r|Ok((r.get(0)?,r.get(1)?))).optional()?;
        if let Some((id, previous)) = existing {
            if previous != digest {
                return Err(Error(
                    "IdempotentParameterMismatch",
                    "The client token was used by an earlier request with other parameters.".into(),
                ));
            }
            return find(tx, "volume", &v.region, &id, None)?.volume(&v.region);
        }
    }
    v.lineage = v.id.clone();
    v.created = stamp(now)?;
    let (from, least) = if !v.source_volume_id.is_empty() {
        let source = find(tx, "volume", &v.region, &v.source_volume_id, None)?.volume(&v.region)?;
        v.zone = source.zone;
        (source.id, source.size_gib)
    } else if !v.snapshot_id.is_empty() {
        let source = usable(tx, &v.region, &v.snapshot_id, now)?;
        v.lineage = source.lineage;
        (source.id, source.size_gib)
    } else {
        if v.size_gib == 0 {
            return Err(Error(
                "MissingParameter",
                "The request must contain the parameter size or snapshotId.".into(),
            ));
        }
        (String::new(), 0)
    };
    if v.size_gib == 0 {
        v.size_gib = least;
    }
    if v.size_gib < least {
        return Err(invalid(format!(
            "The size must be at least that of the source, {least} GiB."
        )));
    }
    if v.kind.is_empty() {
        v.kind = "gp2".into();
    }
    v.settle()?;
    insert(
        tx,
        now,
        Insert {
            kind: "volume",
            region: &v.region,
            id: &v.id,
            token,
            digest,
            from: &from,
        },
        &v,
    )?;
    Ok(v)
}

pub(crate) fn modify_volume(
    tx: &Transaction<'_>,
    now: i64,
    region: &str,
    id: &str,
    change: Change,
) -> Result<(Volume, Volume)> {
    let before = find(tx, "volume", region, id, None)?.volume(region)?;
    let mut after = before.clone();
    after.modified = Some(Modification {
        at: stamp(now)?,
        kind: before.kind.clone(),
        size_gib: before.size_gib,
        iops: before.performance_iops(),
        throughput: before.throughput,
    });
    if change.size_gib != 0 {
        after.size_gib = change.size_gib;
    }
    if after.size_gib < before.size_gib {
        return Err(invalid(format!(
            "The target size must be at least the current size, {} GiB.",
            before.size_gib
        )));
    }
    if !change.kind.is_empty() && change.kind != before.kind {
        after.kind = change.kind;
        after.iops = if matches!(after.kind.as_str(), "gp3" | "io1" | "io2") {
            3000
        } else {
            0
        };
        after.throughput = 0;
    }
    if change.iops != 0 {
        after.iops = change.iops;
    }
    if change.throughput != 0 {
        after.throughput = change.throughput;
    }
    after.settle()?;
    update(tx, id, &after)?;
    Ok((before, after))
}
