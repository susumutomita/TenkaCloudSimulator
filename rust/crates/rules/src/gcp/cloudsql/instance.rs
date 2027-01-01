//! The configuration of an instance: what Cloud SQL accepts and fills in.
use super::reference::{ENTERPRISE, ENTERPRISE_PLUS, Engine, Version, largest_disk, version};
use super::{Error, MOST_TEXT, Unicode, choose, error, flags, int64, invalid, quoted};
use alloc::{collections::BTreeMap, format, string::String, vec::Vec};
use core::{net::Ipv4Addr, ops::Not};
use serde::{Deserialize, Serialize};

const MOST_NETWORKS: usize = 100;
const MOST_LABELS: usize = 50;

/// The stored members of an instance and, after them, those that only a request has.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Instance {
    pub name: String,
    pub region: String,
    pub database_version: String,
    settings: Settings,
    #[serde(skip_serializing)]
    project: String,
    #[serde(skip_serializing)]
    instance_type: String,
    /// Whether the request had one. The password itself is dropped before.
    #[serde(skip_serializing)]
    root_password: bool,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Settings {
    kind: String,
    #[serde(with = "int64")]
    settings_version: i64,
    tier: String,
    edition: String,
    activation_policy: String,
    availability_type: String,
    pricing_plan: String,
    data_disk_type: String,
    #[serde(with = "int64")]
    data_disk_size_gb: i64,
    storage_auto_resize: Option<bool>,
    #[serde(with = "int64")]
    storage_auto_resize_limit: i64,
    deletion_protection_enabled: bool,
    backup_configuration: BackupConfiguration,
    ip_configuration: IpConfiguration,
    #[serde(skip_serializing_if = "Option::is_none")]
    location_preference: Option<LocationPreference>,
    #[serde(skip_serializing_if = "Option::is_none")]
    maintenance_window: Option<MaintenanceWindow>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    database_flags: Vec<FlagValue>,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    user_labels: BTreeMap<String, String>,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
struct BackupConfiguration {
    kind: String,
    enabled: bool,
    #[serde(skip_serializing_if = "String::is_empty")]
    start_time: String,
    #[serde(skip_serializing_if = "Not::not")]
    binary_log_enabled: bool,
    #[serde(skip_serializing_if = "Not::not")]
    point_in_time_recovery_enabled: bool,
    #[serde(skip_serializing_if = "is_zero")]
    transaction_log_retention_days: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    backup_retention_settings: Option<BackupRetention>,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
struct BackupRetention {
    retention_unit: String,
    retained_backups: i64,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
struct IpConfiguration {
    ipv4_enabled: Option<bool>,
    ssl_mode: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    private_network: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    authorized_networks: Vec<AuthorizedNetwork>,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default)]
struct AuthorizedNetwork {
    kind: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    name: String,
    value: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
struct LocationPreference {
    kind: String,
    zone: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    secondary_zone: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
struct MaintenanceWindow {
    kind: String,
    day: i64,
    hour: i64,
    #[serde(skip_serializing_if = "String::is_empty")]
    update_track: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default)]
struct FlagValue {
    name: String,
    value: String,
}

fn is_zero(n: &i64) -> bool {
    *n == 0
}

fn is_name(name: &str) -> bool {
    name.starts_with(|c: char| c.is_ascii_lowercase()) && is_id(name)
}

fn is_id(text: &str) -> bool {
    !text.is_empty()
        && text
            .bytes()
            .all(|b| matches!(b, b'a'..=b'z' | b'0'..=b'9' | b'-'))
}

/// projects/PROJECT/global/networks/NETWORK
fn is_network(name: &str) -> bool {
    name.strip_prefix("projects/")
        .and_then(|rest| rest.split_once("/global/networks/"))
        .is_some_and(|(project, network)| {
            is_id(project) && is_name(network) && network.len() <= 63 && !network.ends_with('-')
        })
}

/// HH:MM of 24 hours.
fn is_clock(text: &str) -> bool {
    let bytes = text.as_bytes();
    let number = |at: usize| match bytes[at..at + 2] {
        [a @ b'0'..=b'9', b @ b'0'..=b'9'] => (a - b'0') * 10 + b - b'0',
        _ => u8::MAX,
    };
    bytes.len() == 5 && bytes[2] == b':' && number(0) < 24 && number(3) < 60
}

/// An IPv4 address or a range of them in CIDR notation, both outside of RFC 1918.
fn is_public(value: &str) -> bool {
    let (address, bits) = match value.split_once('/') {
        Some((address, bits)) => (address, Some(bits)),
        None => (value, None),
    };
    let fits = |bits: &str| {
        bits.bytes().all(|b| b.is_ascii_digit())
            && (bits.len() == 1 || !bits.starts_with('0'))
            && bits.parse::<u8>().is_ok_and(|n| n <= 32)
    };
    address.parse::<Ipv4Addr>().is_ok_and(|a| !a.is_private()) && bits.is_none_or(fits)
}

impl Instance {
    /// Checks what a request asks for and fills in the defaults. stored is the
    /// instance that it changes.
    pub fn accept(
        self,
        project: &str,
        regions: &[&str],
        unicode: Unicode,
        stored: Option<&Self>,
    ) -> Result<Self, Error> {
        if !matches!(self.instance_type.as_str(), "" | "CLOUD_SQL_INSTANCE") {
            return Err(invalid(
                "instanceType must be CLOUD_SQL_INSTANCE: the simulator has no replicas, read pools or external servers.",
            ));
        }
        if !self.project.is_empty() && self.project != project {
            return Err(invalid(
                "instance.project must be the project of the request.",
            ));
        }
        if self.root_password && stored.is_some() {
            return Err(invalid(
                "instance.rootPassword is for the creation of an instance only.",
            ));
        }
        let mut next = Self {
            project: String::new(),
            instance_type: String::new(),
            root_password: false,
            ..self
        };
        choose("instance.region", &mut next.region, regions)?;
        if !is_name(&next.name) || project.len() + 1 + next.name.len() > 98 {
            return Err(invalid(
                "instance.name must have lowercase letters, digits and hyphens, begin with a letter and have at most 98 characters together with the project ID and a colon.",
            ));
        }
        let Some(version) = version(&next.database_version) else {
            return Err(invalid(
                "instance.databaseVersion must be a MySQL version from MYSQL_5_6 to MYSQL_9_7 or a PostgreSQL version from POSTGRES_9_6 to POSTGRES_18, without a minor version, in the simulator.",
            ));
        };
        if stored.is_some_and(|was| was.name != next.name || was.region != next.region) {
            return Err(invalid(
                "The name and the region of an instance cannot be changed.",
            ));
        }
        if stored.is_some_and(|was| was.database_version != next.database_version) {
            return Err(invalid(
                "instance.databaseVersion cannot be changed: a version upgrade needs the database server.",
            ));
        }
        let before = stored.map(|was| &was.settings);
        next.settings
            .accept(version, &next.region, unicode, before)?;
        Ok(next)
    }

    pub fn check_delete(&self) -> Result<(), Error> {
        if self.settings.deletion_protection_enabled {
            return Err(invalid(
                "The instance is protected. Set settings.deletionProtectionEnabled to false before you delete it.",
            ));
        }
        Ok(())
    }

    /// The private network that a change of stored sets.
    pub fn new_network(&self, stored: Option<&Self>) -> Option<&str> {
        let name = &self.settings.ip_configuration.private_network;
        let same = stored.is_some_and(|was| was.settings.ip_configuration.private_network == *name);
        (!name.is_empty() && !same).then_some(name)
    }
}

impl Settings {
    fn accept(
        &mut self,
        version: &Version,
        region: &str,
        unicode: Unicode,
        before: Option<&Self>,
    ) -> Result<(), Error> {
        self.kind = "sql#settings".into();
        self.settings_version = match before {
            None => 1,
            Some(was) if was.settings_version == self.settings_version => was.settings_version + 1,
            Some(_) => {
                return Err(error(
                    412,
                    "conditionNotMet",
                    "settings.settingsVersion is not the current version of the settings. Read the instance and try again.",
                ));
            }
        };
        if self.edition.is_empty() && version.plus_default {
            self.edition = ENTERPRISE_PLUS.into();
        }
        let disks: &[&str] = if self.edition == ENTERPRISE_PLUS {
            &["PD_SSD"]
        } else {
            &["PD_SSD", "PD_HDD"]
        };
        choose(
            "settings.edition",
            &mut self.edition,
            &[ENTERPRISE, ENTERPRISE_PLUS],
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
        choose("settings.dataDiskType", &mut self.data_disk_type, disks)?;
        if self.edition == ENTERPRISE_PLUS && !version.plus {
            return Err(invalid(format!(
                "{} has no Enterprise Plus edition.",
                version.name
            )));
        }
        self.accept_disk(before, unicode)?;
        let (edition, zones) = (self.edition.as_str(), self.availability_type.as_str());
        self.backup_configuration.accept(version, edition, zones)?;
        let network = before.map(|was| was.ip_configuration.private_network.as_str());
        self.ip_configuration.accept(network)?;
        if let Some(place) = &mut self.location_preference {
            place.accept(region, zones == "REGIONAL")?;
        }
        if let Some(window) = &mut self.maintenance_window {
            window.accept()?;
        }
        self.accept_lists(version, unicode)
    }

    fn accept_disk(&mut self, before: Option<&Self>, unicode: Unicode) -> Result<(), Error> {
        let Some(largest) = largest_disk(&self.tier, &self.edition) else {
            return Err(invalid(format!(
                "Invalid settings.tier {} for the {} edition. The simulator has the db-perf-optimized-N machine types for ENTERPRISE_PLUS, and db-f1-micro, db-g1-small and db-custom-CPUS-MEMORY for ENTERPRISE.",
                quoted(&self.tier, 64, unicode),
                self.edition
            )));
        };
        if self.data_disk_size_gb == 0 {
            self.data_disk_size_gb = 10;
        }
        self.storage_auto_resize.get_or_insert(true);
        let (size, limit) = (self.data_disk_size_gb, self.storage_auto_resize_limit);
        if !(10..=largest).contains(&size) {
            return Err(invalid(format!(
                "settings.dataDiskSizeGb must be from 10 to {largest} for this machine type."
            )));
        }
        if limit != 0 && !(size..=largest).contains(&limit) {
            return Err(invalid(format!(
                "settings.storageAutoResizeLimit must be 0 or from the disk size to {largest}."
            )));
        }
        let changes =
            |was: &Self| size < was.data_disk_size_gb || self.data_disk_type != was.data_disk_type;
        if before.is_some_and(changes) {
            return Err(invalid(
                "The disk of an instance can grow, but it cannot shrink or change its type.",
            ));
        }
        Ok(())
    }

    fn accept_lists(&self, version: &Version, unicode: Unicode) -> Result<(), Error> {
        for (at, given) in self.database_flags.iter().enumerate() {
            let name = given.name.as_str();
            let Some(flag) = flags::all().find(|f| f.name == name && f.is_for(version)) else {
                return Err(invalid(format!(
                    "The simulator does not support the database flag {} for {}. flags.list names the ones that it does.",
                    quoted(name, 64, unicode),
                    version.name
                )));
            };
            if self.database_flags[..at].iter().any(|f| f.name == name) {
                return Err(invalid(format!("The database flag {name} appears twice.")));
            }
            if !flag.accepts(&given.value) {
                return Err(invalid(format!(
                    "The value of the database flag {name} is not one that flags.list allows."
                )));
            }
        }
        let fits = |text: &str| {
            let mut chars = text.chars();
            chars.by_ref().take(63).all(unicode.is_label) && chars.next().is_none()
        };
        let is_key = |key: &str| key.starts_with(unicode.is_lowercase) && fits(key);
        if !self.user_labels.iter().all(|(k, v)| is_key(k) && fits(v)) {
            return Err(invalid(
                "A key and a value of settings.userLabels have at most 63 lowercase letters, digits, underscores and hyphens. A key begins with a letter.",
            ));
        }
        if self.user_labels.len() > MOST_LABELS {
            return Err(invalid("An instance has at most 50 user labels."));
        }
        Ok(())
    }
}

impl BackupConfiguration {
    fn accept(&mut self, version: &Version, edition: &str, zones: &str) -> Result<(), Error> {
        self.kind = "sql#backupConfiguration".into();
        let logs = self.binary_log_enabled || self.point_in_time_recovery_enabled;
        let days = if edition == ENTERPRISE_PLUS { 35 } else { 7 };
        if !self.start_time.is_empty() && !is_clock(&self.start_time) {
            return Err(invalid(
                "backupConfiguration.startTime must be a time in the 24 hour format HH:MM.",
            ));
        }
        if self.binary_log_enabled && version.engine != Engine::Mysql {
            return Err(invalid(
                "backupConfiguration.binaryLogEnabled is for MySQL only.",
            ));
        }
        if logs && !self.enabled {
            return Err(invalid(
                "Binary logging and point-in-time recovery need backupConfiguration.enabled.",
            ));
        }
        if zones == "REGIONAL" && !logs {
            return Err(invalid(
                "A REGIONAL instance needs automated backups with point-in-time recovery or, for MySQL, binary logging.",
            ));
        }
        if !(0..=days).contains(&self.transaction_log_retention_days) {
            return Err(invalid(format!(
                "backupConfiguration.transactionLogRetentionDays must be from 1 to {days} for this edition."
            )));
        }
        let Some(retention) = &mut self.backup_retention_settings else {
            return Ok(());
        };
        if !(1..=365).contains(&retention.retained_backups) {
            return Err(invalid(
                "backupRetentionSettings.retainedBackups must be from 1 to 365.",
            ));
        }
        let unit = &mut retention.retention_unit;
        choose("backupRetentionSettings.retentionUnit", unit, &["COUNT"])
    }
}

impl IpConfiguration {
    /// before is the private network of the instance that is changed.
    fn accept(&mut self, before: Option<&str>) -> Result<(), Error> {
        let public = *self.ipv4_enabled.get_or_insert(true);
        let name = self.private_network.as_str();
        let name = name
            .strip_prefix("https://www.googleapis.com/compute/v1")
            .unwrap_or(name);
        self.private_network = name.strip_prefix('/').unwrap_or(name).into();
        if !self.private_network.is_empty() && !is_network(&self.private_network) {
            return Err(invalid(
                "ipConfiguration.privateNetwork must have the form projects/PROJECT/global/networks/NETWORK.",
            ));
        }
        if self.private_network.is_empty() && before.is_some_and(|was| !was.is_empty()) {
            return Err(invalid(
                "ipConfiguration.privateNetwork can be changed, but it cannot be removed.",
            ));
        }
        if self.private_network.is_empty() && !public {
            return Err(invalid(
                "An instance needs ipConfiguration.ipv4Enabled or a privateNetwork.",
            ));
        }
        if self.authorized_networks.len() > MOST_NETWORKS {
            return Err(invalid(
                "An instance has at most 100 authorized networks in the simulator.",
            ));
        }
        for network in &mut self.authorized_networks {
            network.kind = "sql#aclEntry".into();
            if !is_public(&network.value) || network.name.len() > MOST_TEXT {
                return Err(invalid(
                    "An authorized network needs as its value an IPv4 address or a range in CIDR notation that is not in the RFC 1918 ranges.",
                ));
            }
        }
        choose(
            "ipConfiguration.sslMode",
            &mut self.ssl_mode,
            &[
                "ALLOW_UNENCRYPTED_AND_ENCRYPTED",
                "ENCRYPTED_ONLY",
                "TRUSTED_CLIENT_CERTIFICATE_REQUIRED",
            ],
        )
    }
}

impl LocationPreference {
    fn accept(&mut self, region: &str, has_two_zones: bool) -> Result<(), Error> {
        self.kind = "sql#locationPreference".into();
        let in_region = |zone: &str| {
            zone.strip_prefix(region)
                .and_then(|rest| rest.strip_prefix('-'))
                .is_some_and(|letter| matches!(letter.as_bytes(), [b'a'..=b'f']))
        };
        let second = self.secondary_zone.as_str();
        let second_fits =
            second.is_empty() || in_region(second) && second != self.zone && has_two_zones;
        if in_region(&self.zone) && second_fits {
            return Ok(());
        }
        Err(invalid(
            "settings.locationPreference needs a zone of the region of the instance, and another one as secondaryZone only if availabilityType is REGIONAL.",
        ))
    }
}

impl MaintenanceWindow {
    fn accept(&mut self) -> Result<(), Error> {
        self.kind = "sql#maintenanceWindow".into();
        let track = self.update_track.as_str();
        if (1..=7).contains(&self.day)
            && (0..=23).contains(&self.hour)
            && matches!(track, "" | "canary" | "stable" | "week5")
        {
            return Ok(());
        }
        Err(invalid(
            "settings.maintenanceWindow needs a day from 1 to 7, an hour from 0 to 23, and canary, stable or week5 as its updateTrack.",
        ))
    }
}
