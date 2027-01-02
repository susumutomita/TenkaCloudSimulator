use super::*;
#[derive(Default, Serialize, Deserialize, Clone, Debug)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Lock {
    pub mode: String,
    #[serde(serialize_with = "timestamp")]
    pub created: String,
    #[serde(skip_serializing_if = "zero")]
    pub cool_off: i64,
    #[serde(serialize_with = "timestamp")]
    pub cool_off_end: String,
    #[serde(skip_serializing_if = "zero")]
    pub days: i64,
    #[serde(serialize_with = "timestamp")]
    pub expires: String,
}
#[derive(Default, Serialize, Deserialize, Clone, Debug)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Tiering {
    pub operation: String,
    #[serde(serialize_with = "timestamp")]
    pub started: String,
    #[serde(serialize_with = "timestamp")]
    pub archived: String,
    #[serde(serialize_with = "timestamp")]
    pub until: String,
}
impl Snapshot {
    // Time-dependent projections are never written back as lock or tier settings.
    pub(super) fn project(&mut self, now: i64) -> Result<()> {
        let now = OffsetDateTime::from_unix_timestamp_nanos(i128::from(now) * 1_000_000)
            .map_err(|_| internal())?;
        parse(&self.started)?;
        let completed = parse(&self.completed)?;
        let deadline = parse(&self.deadline)?;
        if self.state == "pending" && now >= deadline {
            self.state = "error".into();
        }
        self.lock_state.clear();
        if let Some(lock) = &self.lock {
            let start = parse(&lock.created)?.max(completed);
            let mut end = parse(&lock.expires)?;
            let cool = parse(&lock.cool_off_end)?;
            if lock.days > 0 {
                let seconds = lock.days.checked_mul(86400).ok_or_else(internal)?;
                end = start
                    .checked_add(time::Duration::seconds(seconds))
                    .ok_or_else(internal)?;
            }
            if self.state != "error" {
                self.lock_state = if self.state == "completed" && now >= end {
                    "expired"
                } else if now < cool {
                    "compliance-cooloff"
                } else {
                    &lock.mode
                }
                .into();
            }
        }
        self.storage_tier = "standard".into();
        self.restore_expiry.clear();
        if let Some(t) = &self.tiering {
            parse(&t.started)?;
            parse(&t.archived)?;
            let until = parse(&t.until)?;
            if t.operation == "temporary-restore" && now < until {
                self.restore_expiry = t.until.clone();
            } else if t.operation != "permanent-restore" {
                self.storage_tier = "archive".into();
            }
        }
        Ok(())
    }
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Rule {
    resource_type: String,
    retention_period: Retention,
    resource_tags: Option<Vec<Tag>>,
    exclude_resource_tags: Option<Vec<Tag>>,
}
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Retention {
    retention_period_value: i64,
}
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Tag {
    resource_tag_key: String,
    resource_tag_value: String,
}
impl Rule {
    fn days(&self, kind: &str, tags: &Tags) -> i64 {
        if !matches!(
            (self.resource_type.as_str(), kind),
            ("EBS_VOLUME", "volume") | ("EBS_SNAPSHOT", "snapshot")
        ) {
            return 0;
        }
        let has = |tag: &Tag| tags.get(&tag.resource_tag_key) == Some(&tag.resource_tag_value);
        let include = self.resource_tags.as_deref().unwrap_or_default();
        let matches = if include.is_empty() {
            !self.exclude_resource_tags.iter().flatten().any(has)
        } else {
            include.iter().any(has)
        };
        if matches {
            self.retention_period.retention_period_value
        } else {
            0
        }
    }
}
fn rules(tx: &Transaction<'_>, region: &str) -> Result<Vec<Rule>> {
    let mut stmt=tx.prepare("SELECT document,tags FROM aws_catalog_resources WHERE service='rbin' AND region=? AND kind='rule' AND parent='' ORDER BY seq")?;
    let mut rows = stmt.query([region])?;
    let mut out = Vec::new();
    while let Some(row) = rows.next()? {
        let _: Option<Tags> =
            serde_json::from_str(&row.get::<_, String>(1)?).map_err(|_| internal())?;
        out.push(serde_json::from_str(&row.get::<_, String>(0)?).map_err(|_| internal())?);
    }
    Ok(out)
}

pub(crate) fn delete(
    tx: &Transaction<'_>,
    now: i64,
    kind: &str,
    region: &str,
    id: &str,
) -> Result<()> {
    let retention = rules(tx, region)?;
    let stored = find(tx, kind, region, id, None)?;
    let tags = if kind == "snapshot" {
        let s = stored.snapshot(region, now)?;
        if !matches!(s.lock_state.as_str(), "" | "expired") {
            return Err(Error(
                "IncorrectState",
                format!(
                    "The snapshot '{id}' is locked ({}) and cannot be deleted.",
                    s.lock_state
                ),
            ));
        }
        s.tags
    } else {
        stored.volume(region)?.tags
    };
    let days = retention
        .iter()
        .map(|r| r.days(kind, &tags))
        .max()
        .unwrap_or(0)
        .max(0);
    if days == 0 {
        one(tx.execute("DELETE FROM aws_ebs_resources WHERE id=?", [id])?)?;
    } else {
        let exit = days
            .checked_mul(86_400_000)
            .and_then(|span| now.checked_add(span))
            .ok_or_else(internal)?;
        one(tx.execute("UPDATE aws_ebs_resources SET token=NULL, document=json_set(document,'$.Bin',json_object('Entered',?,'Exit',?)) WHERE id=?",params![now,exit,id])?)?;
    }
    sweep(tx, now)
}
fn count(tags: &Tags) -> usize {
    tags.keys()
        .filter(|k| !k.to_ascii_lowercase().starts_with("aws:"))
        .count()
}
pub(crate) fn change_tags(
    tx: &Transaction<'_>,
    kind: &str,
    region: &str,
    id: &str,
    now: i64,
    change: impl FnOnce(&mut Tags),
) -> Result<()> {
    let stored = find(tx, kind, region, id, Some(now))?;
    let edit = |tags: &mut Tags| -> Result<()> {
        let limit = count(tags).max(50);
        change(tags);
        if tags
            .iter()
            .any(|(k, v)| k.is_empty() || k.len() > 128 || v.len() > 256)
        {
            return Err(Error(
                "InvalidParameterValue",
                "Tag keys have 1 to 128 and tag values up to 256 bytes.".into(),
            ));
        }
        if count(tags) > limit {
            return Err(Error(
                "TagLimitExceeded",
                "A resource has at most 50 tags.".into(),
            ));
        }
        Ok(())
    };
    if kind == "volume" {
        let mut v = stored.volume(region)?;
        edit(&mut v.tags)?;
        update(tx, id, &v)
    } else {
        let mut s = stored.snapshot(region, now)?;
        edit(&mut s.tags)?;
        update(tx, id, &s)
    }
}
