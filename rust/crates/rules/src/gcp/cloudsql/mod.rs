//! Cloud SQL instance metadata for the provider's transaction adapter.
//! The adapter supplies the complete, merged ordinary configuration. It must
//! keep unrelated settings intact and validate extended settings separately.
//! A stored instance never implies a running database.
use alloc::{
    format,
    string::{String, ToString},
};

#[derive(Debug, PartialEq, Eq)]
pub struct Error {
    pub code: u16,
    pub reason: &'static str,
    pub message: String,
}

fn invalid(message: impl Into<String>) -> Error {
    Error {
        code: 400,
        reason: "invalid",
        message: message.into(),
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Instance {
    pub name: String,
    pub region: String,
    pub database_version: String,
    pub settings_version: i64,
    pub tier: String,
    pub edition: String,
    pub activation_policy: String,
    pub availability_type: String,
    pub pricing_plan: String,
    pub disk_type: String,
    pub disk_gb: i64,
    pub auto_resize: Option<bool>,
    pub resize_limit: i64,
    pub deletion_protection: bool,
    pub backups_enabled: bool,
    pub binary_log_enabled: bool,
    pub point_in_time_recovery: bool,
    pub maintenance: Option<Maintenance>,
    pub user_labels: alloc::collections::BTreeMap<String, String>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Maintenance {
    pub day: i32,
    pub hour: i32,
    pub update_track: String,
}

fn choose(field: &str, value: &mut String, allowed: &[&str]) -> Result<(), Error> {
    if value.is_empty() {
        *value = allowed
            .first()
            .ok_or_else(|| invalid("No configured region."))?
            .to_string();
    }
    if !allowed.contains(&value.as_str()) {
        return Err(invalid(format!(
            "{field} must be {} in the simulator.",
            allowed.join(" or ")
        )));
    }
    Ok(())
}

fn disk_limit(tier: &str, plus: bool) -> Option<i64> {
    if let Some((_, _, disk)) = TIERS
        .iter()
        .find(|(name, _, _)| *name == tier && name.starts_with("db-perf-optimized-") == plus)
    {
        return i64::try_from(*disk).ok();
    }
    if plus {
        return None;
    }
    let (cpu, mem) = tier.strip_prefix("db-custom-")?.split_once('-')?;
    if cpu.len() > 2
        || !(4..=6).contains(&mem.len())
        || [cpu, mem]
            .iter()
            .any(|s| s.starts_with('0') || !s.bytes().all(|b| b.is_ascii_digit()))
    {
        return None;
    }
    let cpu = cpu.parse::<i64>().ok()?;
    let mem = mem.parse::<i64>().ok()?;
    ((cpu == 1 || cpu % 2 == 0)
        && cpu <= 96
        && mem % 256 == 0
        && mem >= 3840
        && (cpu * 9 * 1024..=cpu * 65 * 1024).contains(&(mem * 10)))
    .then_some(65536)
}

impl Instance {
    /// Consume a candidate so failed patches cannot mutate the previous value.
    pub fn normalize(
        mut self,
        project: &str,
        regions: &[&str],
        before: Option<&Self>,
    ) -> Result<Self, Error> {
        choose("instance.region", &mut self.region, regions)?;
        if !self.name.starts_with(|c: char| c.is_ascii_lowercase())
            || self
                .name
                .bytes()
                .any(|b| !b.is_ascii_lowercase() && !b.is_ascii_digit() && b != b'-')
            || project.len() + 1 + self.name.len() > 98
        {
            return Err(invalid(
                "instance.name must have lowercase letters, digits and hyphens, begin with a letter and have at most 98 characters together with the project ID and a colon.",
            ));
        }
        let (supports_plus, default_plus) = match self.database_version.as_str() {
            "MYSQL_5_6" | "MYSQL_5_7" | "POSTGRES_9_6" | "POSTGRES_10" | "POSTGRES_11" => {
                (false, false)
            }
            "MYSQL_8_0" | "POSTGRES_12" | "POSTGRES_13" | "POSTGRES_14" | "POSTGRES_15" => {
                (true, false)
            }
            "MYSQL_8_4" | "MYSQL_9_7" | "POSTGRES_16" | "POSTGRES_17" | "POSTGRES_18" => {
                (true, true)
            }
            _ => {
                return Err(invalid(
                    "instance.databaseVersion must be a MySQL version from MYSQL_5_6 to MYSQL_9_7 or a PostgreSQL version from POSTGRES_9_6 to POSTGRES_18, without a minor version, in the simulator.",
                ));
            }
        };
        if let Some(old) = before {
            if old.name != self.name || old.region != self.region {
                return Err(invalid(
                    "The name and the region of an instance cannot be changed.",
                ));
            }
            if old.database_version != self.database_version {
                return Err(invalid(
                    "instance.databaseVersion cannot be changed: a version upgrade needs the database server.",
                ));
            }
            if old.settings_version != self.settings_version {
                return Err(Error{code:412,reason:"conditionNotMet",message:"settings.settingsVersion is not the current version of the settings. Read the instance and try again.".into()});
            }
            self.settings_version = old.settings_version.wrapping_add(1);
        } else {
            self.settings_version = 1
        }
        if self.edition.is_empty() && default_plus {
            self.edition = "ENTERPRISE_PLUS".into()
        }
        choose(
            "settings.edition",
            &mut self.edition,
            &["ENTERPRISE", "ENTERPRISE_PLUS"],
        )?;
        choose(
            "settings.activationPolicy",
            &mut self.activation_policy,
            &["ALWAYS", "NEVER"],
        )?;
        choose(
            "settings.availabilityType",
            &mut self.availability_type,
            &["ZONAL", "REGIONAL"],
        )?;
        choose("settings.pricingPlan", &mut self.pricing_plan, &["PER_USE"])?;
        let plus = self.edition == "ENTERPRISE_PLUS";
        choose(
            "settings.dataDiskType",
            &mut self.disk_type,
            if plus {
                &["PD_SSD"]
            } else {
                &["PD_SSD", "PD_HDD"]
            },
        )?;
        if plus && !supports_plus {
            return Err(invalid(format!(
                "{} has no Enterprise Plus edition.",
                self.database_version
            )));
        }
        let limit=disk_limit(&self.tier,plus).ok_or_else(||invalid(format!("Invalid settings.tier {:?} for the {} edition. The simulator has the db-perf-optimized-N machine types for ENTERPRISE_PLUS, and db-f1-micro, db-g1-small and db-custom-CPUS-MEMORY for ENTERPRISE.",self.tier.chars().take(64).collect::<String>(),self.edition)))?;
        if self.disk_gb == 0 {
            self.disk_gb = 10
        }
        self.auto_resize.get_or_insert(true);
        if !(10..=limit).contains(&self.disk_gb) {
            return Err(invalid(format!(
                "settings.dataDiskSizeGb must be from 10 to {limit} for this machine type."
            )));
        }
        if self.resize_limit != 0 && !(self.disk_gb..=limit).contains(&self.resize_limit) {
            return Err(invalid(format!(
                "settings.storageAutoResizeLimit must be 0 or from the disk size to {limit}."
            )));
        }
        if before.is_some_and(|old| self.disk_gb < old.disk_gb || self.disk_type != old.disk_type) {
            return Err(invalid(
                "The disk of an instance can grow, but it cannot shrink or change its type.",
            ));
        }
        if self.binary_log_enabled && !self.database_version.starts_with("MYSQL_") {
            return Err(invalid(
                "backupConfiguration.binaryLogEnabled is for MySQL only.",
            ));
        }
        let logs = self.binary_log_enabled || self.point_in_time_recovery;
        if logs && !self.backups_enabled {
            return Err(invalid(
                "Binary logging and point-in-time recovery need backupConfiguration.enabled.",
            ));
        }
        if self.availability_type == "REGIONAL" && !logs {
            return Err(invalid(
                "A REGIONAL instance needs automated backups with point-in-time recovery or, for MySQL, binary logging.",
            ));
        }
        if self.maintenance.as_ref().is_some_and(|w| {
            !(1..=7).contains(&w.day)
                || !(0..=23).contains(&w.hour)
                || !matches!(w.update_track.as_str(), "" | "canary" | "stable" | "week5")
        }) {
            return Err(invalid(
                "settings.maintenanceWindow needs a day from 1 to 7, an hour from 0 to 23, and canary, stable or week5 as its updateTrack.",
            ));
        }
        Ok(self)
    }

    pub fn check_delete(&self) -> Result<(), Error> {
        if self.deletion_protection {
            return Err(invalid(
                "The instance is protected. Set settings.deletionProtectionEnabled to false before you delete it.",
            ));
        }
        Ok(())
    }

    pub fn show<'a>(&'a self, project: &'a str, created: &'a str) -> View<'a> {
        View {
            instance: self,
            project,
            created,
            kind: "sql#instance",
            state: "PENDING_CREATE",
            instance_type: "CLOUD_SQL_INSTANCE",
            backend_type: "SECOND_GEN",
            connection_name: format!("{project}:{}:{}", self.region, self.name),
            self_link: format!(
                "https://sqladmin.googleapis.com/v1/projects/{project}/instances/{}",
                self.name
            ),
        }
    }
}

pub struct View<'a> {
    pub instance: &'a Instance,
    pub project: &'a str,
    pub created: &'a str,
    pub kind: &'static str,
    pub state: &'static str,
    pub instance_type: &'static str,
    pub backend_type: &'static str,
    pub connection_name: String,
    pub self_link: String,
}

/// Check the project snapshot after validating the candidate, before insertion.
pub fn check_insert(taken: bool, count: i64) -> Result<(), Error> {
    if taken {
        return Err(Error {
            code: 409,
            reason: "instanceAlreadyExists",
            message: "The Cloud SQL instance already exists.".into(),
        });
    }
    if count >= 50 {
        return Err(Error {
            code: 429,
            reason: "quotaExceeded",
            message: "The simulator stores at most 50 instances. Delete an instance first.".into(),
        });
    }
    Ok(())
}

pub const REGIONS: &[&str] = &[
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
];
pub const TIERS: &[(&str, u64, u64)] = &[
    ("db-f1-micro", 614 << 20, 3054),
    ("db-g1-small", (17 << 30) / 10, 3054),
    ("db-perf-optimized-N-2", 16 << 30, 65536),
    ("db-perf-optimized-N-4", 32 << 30, 65536),
    ("db-perf-optimized-N-8", 64 << 30, 65536),
    ("db-perf-optimized-N-16", 128 << 30, 65536),
    ("db-perf-optimized-N-32", 256 << 30, 65536),
    ("db-perf-optimized-N-48", 384 << 30, 65536),
    ("db-perf-optimized-N-64", 512 << 30, 65536),
    ("db-perf-optimized-N-80", 640 << 30, 65536),
    ("db-perf-optimized-N-96", 768 << 30, 65536),
    ("db-perf-optimized-N-128", 864 << 30, 65536),
];

pub const WITHDRAWN: &str = "The request was withdrawn: its target was deleted before a database server could carry it out.";
pub const PENDING_WARNING: &str = "The simulator has no database server, so this operation stays PENDING. Passwords are not kept. Cloud SQL itself accepts databases, users, backups and changes only when the instance runs.";

#[derive(Clone, Copy)]
pub enum Action<'a> {
    Flags,
    Tiers,
    Operations,
    Operation(&'a str),
    Patch(&'a str),
    Insert,
    List,
    Get(&'a str),
    Delete(&'a str),
}
impl Action<'_> {
    pub fn permission(self) -> &'static str {
        match self {
            Self::Tiers | Self::Flags => "",
            Self::Insert => "cloudsql.instances.create",
            Self::List | Self::Operations => "cloudsql.instances.list",
            Self::Patch(_) => "cloudsql.instances.get, cloudsql.instances.update",
            Self::Get(_) | Self::Operation(_) => "cloudsql.instances.get",
            Self::Delete(_) => "cloudsql.instances.delete",
        }
    }

    /// The configured project and its owner decide.
    pub fn authorize(
        self,
        (project, selected): (&str, &str),
        (own, owner): (&str, &str),
    ) -> Result<(), Error> {
        let permission = self.permission();
        if selected.is_empty() || project != own || (!permission.is_empty() && selected != owner) {
            let need = if permission.is_empty() {
                "access"
            } else {
                permission
            };
            return Err(Error {
                code: 403,
                reason: "notAuthorized",
                message: format!(
                    "The client is not authorized to make this request. It needs {need} on the project. Only the owner of the local project has its permissions."
                ),
            });
        }
        Ok(())
    }
}

pub const STORED_WARNING: &str = "The simulator has no database server, so only the stored configuration has changed. Cloud SQL itself accepts databases, users, backups and changes only when the instance runs.";

#[derive(Clone, Copy)]
pub enum Change {
    Create,
    Update,
    Delete,
}
impl Change {
    pub fn record(self, now: &str) -> (&'static str, &str) {
        match self {
            Self::Create => ("CREATE", ""),
            Self::Update => ("UPDATE", now),
            Self::Delete => ("DELETE", now),
        }
    }
}

pub fn warning(kind: &str, ended: &str) -> Option<&'static str> {
    if ended.is_empty() {
        Some(PENDING_WARNING)
    } else if kind == "UPDATE" {
        Some(STORED_WARNING)
    } else {
        None
    }
}

pub fn page_size(value: &str) -> Result<usize, Error> {
    if value.is_empty() {
        return Ok(100);
    }
    value
        .parse::<i64>()
        .ok()
        .filter(|n| *n > 0)
        .map(|n| n.min(100) as usize)
        .ok_or_else(|| invalid("maxResults must be a positive integer."))
}

pub mod flags;
