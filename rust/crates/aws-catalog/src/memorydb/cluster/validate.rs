use super::*;
const REDIS: &[&str] = &["6.2", "7.0", "7.1"];
const VALKEY: &[&str] = &["7.2"];

fn node_type(name: &str) -> Result<()> {
    let supported = match name.rsplit_once('.') {
        Some(("db.r7g" | "db.r6g", size)) => matches!(
            size,
            "large" | "xlarge" | "2xlarge" | "4xlarge" | "8xlarge" | "12xlarge" | "16xlarge"
        ),
        Some(("db.r6gd", size)) => matches!(size, "xlarge" | "2xlarge" | "4xlarge" | "8xlarge"),
        Some(("db.t4g", size)) => matches!(size, "small" | "medium"),
        _ => false,
    };
    if !supported {
        return Err(invalid(format!(
            "NodeType {name} is not a supported MemoryDB node type."
        )));
    }
    Ok(())
}

fn engine(name: &str, version: &str) -> Result<()> {
    let versions = match name {
        "redis" => REDIS,
        "valkey" => VALKEY,
        _ => return Err(invalid("Engine must be redis or valkey.")),
    };
    if !versions.contains(&version) {
        return Err(invalid(format!(
            "EngineVersion {version} is not supported for {name}; use one of {} (MAJOR.MINOR only).",
            versions.join(", ")
        )));
    }
    Ok(())
}

fn version(s: &str) -> (i64, i64) {
    let (a, b) = s.split_once('.').unwrap_or((s, ""));
    (a.parse().unwrap_or_default(), b.parse().unwrap_or_default())
}
fn minutes(s: &str) -> Option<usize> {
    let mut parts = s.split(':');
    let day = parts.next()?;
    let day = ["sun", "mon", "tue", "wed", "thu", "fri", "sat"]
        .iter()
        .position(|v| *v == day)?;
    let pair = |s: &str| {
        (s.len() == 2 && s.bytes().all(|b| b.is_ascii_digit()))
            .then(|| s.parse::<usize>().ok())
            .flatten()
    };
    let hour = pair(parts.next()?)?;
    let minute = pair(parts.next()?)?;
    (parts.next().is_none() && hour < 24 && minute < 60).then_some(day * 1440 + hour * 60 + minute)
}
pub(super) fn window(s: &str) -> Result<()> {
    const WEEK: usize = 7 * 1440;
    const FORMAT: &str = "MaintenanceWindow must use the format ddd:hh24:mi-ddd:hh24:mi, for example sun:23:00-mon:01:30.";
    let (start, end) = s
        .split_once('-')
        .and_then(|(a, b)| Some((minutes(a)?, minutes(b)?)))
        .ok_or_else(|| invalid(FORMAT))?;
    if (end + WEEK - start) % WEEK < 60 {
        return Err(invalid(
            "The minimum maintenance window is a 60 minute period.",
        ));
    }
    Ok(())
}

fn count(v: &Fields, key: &str, field: &str) -> Option<i64> {
    let Raw::Object(obj) = v.get(key)? else {
        return None;
    };
    integer(obj.get(field)?)
}
fn optional<'a>(v: &'a Fields, key: &str) -> Option<&'a str> {
    if let Some(Raw::String(s)) = v.get(key) {
        Some(s)
    } else {
        None
    }
}
fn flag(v: &Fields, key: &str) -> Option<bool> {
    if let Some(Raw::Bool(b)) = v.get(key) {
        Some(*b)
    } else {
        None
    }
}
fn assign(v: &Fields, key: &str, out: &mut String) {
    if let Some(s) = optional(v, key) {
        s.clone_into(out);
    }
}

impl Cluster {
    fn network(&self) -> Result<()> {
        if !self.discovery.is_empty()
            && self.network_type != "dual_stack"
            && self.network_type != self.discovery
        {
            return Err(combination(format!(
                "IpDiscovery {} is not compatible with NetworkType {}.",
                self.discovery, self.network_type
            )));
        }
        Ok(())
    }
    fn tls(&self) -> Result<()> {
        if !self.tls_enabled && self.acl_name != "open-access" {
            return Err(combination(
                "Clusters that do not have TLS enabled must use the open-access ACL.",
            ));
        }
        Ok(())
    }
    fn shape(&self) -> Result<()> {
        if self.shards < 1 {
            return Err(invalid("NumShards must be at least 1."));
        }
        if !(0..=5).contains(&self.replicas) {
            return Err(invalid("NumReplicasPerShard must be from 0 to 5."));
        }
        if self.shards > 90 || self.nodes() > 90 {
            return Err(fault(
                "limit",
                "NodeQuotaForClusterExceededFault",
                "A cluster has at most 90 nodes.",
            ));
        }
        Ok(())
    }
    fn groups(&self) -> Result<()> {
        if self.security_groups.iter().any(String::is_empty) {
            return Err(invalid("A security group ID must not be empty."));
        }
        Ok(())
    }

    pub(super) fn create(v: &Fields) -> Result<Self> {
        let mut c = Self {
            node_type: text(v, "NodeType").into(),
            acl_name: text(v, "ACLName").into(),
            description: text(v, "Description").into(),
            parameter_group_name: text(v, "ParameterGroupName").into(),
            subnet_group_name: text(v, "SubnetGroupName").into(),
            maintenance_window: text(v, "MaintenanceWindow").into(),
            engine: text(v, "Engine").into(),
            engine_version: text(v, "EngineVersion").into(),
            network_type: optional(v, "NetworkType").unwrap_or("ipv4").into(),
            discovery: text(v, "IpDiscovery").into(),
            tls_enabled: flag(v, "TLSEnabled").unwrap_or(true),
            auto_minor: flag(v, "AutoMinorVersionUpgrade"),
            retention: v.get("SnapshotRetentionLimit").and_then(integer),
            shards: v.get("NumShards").and_then(integer).unwrap_or(1),
            replicas: v.get("NumReplicasPerShard").and_then(integer).unwrap_or(1),
            security_groups: strings(v.get("SecurityGroupIds")),
            ..Self::default()
        };
        node_type(&c.node_type)?;
        if c.engine.is_empty() {
            c.engine = match c.engine_version.as_str() {
                v if v.is_empty() || VALKEY.contains(&v) => "valkey",
                v if REDIS.contains(&v) => "redis",
                v => {
                    return Err(invalid(format!(
                        "EngineVersion {v} is not a supported MemoryDB engine version."
                    )));
                }
            }
            .into();
        }
        if c.engine_version.is_empty() {
            c.engine_version = match c.engine.as_str() {
                "redis" => REDIS[0],
                "valkey" => VALKEY[0],
                _ => "",
            }
            .into();
        }
        engine(&c.engine, &c.engine_version)?;
        match (
            c.node_type.starts_with("db.r6gd."),
            flag(v, "DataTiering").unwrap_or_default(),
        ) {
            (true, false) => {
                return Err(combination("DataTiering must be true for r6gd node types."));
            }
            (false, true) => {
                return Err(combination(
                    "Data tiering is only supported for r6gd node types.",
                ));
            }
            _ => (),
        }
        c.network()?;
        if !c.maintenance_window.is_empty() {
            window(&c.maintenance_window)?;
        }
        c.groups()?;
        c.shape()?;
        c.tls()?;
        Ok(c)
    }

    pub(super) fn updated(&self, v: &Fields) -> Result<Self> {
        let mut c = self.clone();
        assign(v, "Description", &mut c.description);
        if v.contains_key("SecurityGroupIds") {
            c.security_groups = strings(v.get("SecurityGroupIds"));
            c.groups()?;
        }
        if let Some(s) = optional(v, "MaintenanceWindow") {
            window(s)?;
            c.maintenance_window = s.into();
        }
        assign(v, "ParameterGroupName", &mut c.parameter_group_name);
        if let Some(n) = v.get("SnapshotRetentionLimit").and_then(integer) {
            c.retention = Some(n);
        }
        if let Some(s) = optional(v, "NodeType") {
            node_type(s)?;
            if s.starts_with("db.r6gd.") != c.node_type.starts_with("db.r6gd.") {
                return Err(combination(
                    "A cluster cannot move between data tiering (r6gd) and other node types.",
                ));
            }
            c.node_type = s.into();
        }
        if optional(v, "Engine").is_some() || optional(v, "EngineVersion").is_some() {
            assign(v, "Engine", &mut c.engine);
            assign(v, "EngineVersion", &mut c.engine_version);
            engine(&c.engine, &c.engine_version)?;
            if self.engine == "valkey" && c.engine == "redis" {
                return Err(invalid(
                    "A Valkey cluster cannot be changed to the Redis OSS engine.",
                ));
            }
            if version(&c.engine_version) < version(&self.engine_version) {
                return Err(invalid(format!(
                    "EngineVersion {} is older than {}; engine versions cannot be downgraded.",
                    c.engine_version, self.engine_version
                )));
            }
        }
        if let Some(n) = count(v, "ReplicaConfiguration", "ReplicaCount") {
            c.replicas = n;
        }
        if let Some(n) = count(v, "ShardConfiguration", "ShardCount") {
            c.shards = n;
        }
        c.shape()?;
        assign(v, "ACLName", &mut c.acl_name);
        c.tls()?;
        assign(v, "IpDiscovery", &mut c.discovery);
        c.network()?;
        Ok(c)
    }
}
