//! A strict Query reader shared with stack compilation. Unknown fields are
//! reported in key order and mutations must finish parsing before any writes.
use super::*;
mod action;
pub(crate) use action::{listener, targets};
pub(crate) struct Form {
    values: Tags,
    used: BTreeSet<String>,
}
impl Form {
    pub(crate) fn new(values: Tags) -> Self {
        Self {
            values,
            used: BTreeSet::new(),
        }
    }
    pub(crate) fn get(&mut self, key: &str) -> Option<String> {
        let value = self.values.get(key)?;
        self.used.insert(key.into());
        Some(value.clone())
    }
    pub(super) fn text(&mut self, key: &str) -> String {
        self.get(key).unwrap_or_default()
    }
    pub(super) fn integer(&mut self, key: &str, low: i64, high: i64) -> Result<Option<i64>> {
        let Some(value) = self.get(key) else {
            return Ok(None);
        };
        value
            .parse::<i64>()
            .ok()
            .filter(|n| (low..=high).contains(n) && n.to_string() == value)
            .map(Some)
            .ok_or_else(|| {
                invalid(format!(
                    "Field {key} must be an integer from {low} to {high}."
                ))
            })
    }
    fn boolean(&mut self, key: &str) -> Result<Option<bool>> {
        self.get(key)
            .map(|v| {
                v.parse()
                    .map_err(|_| invalid(format!("Field {key} must be true or false.")))
            })
            .transpose()
    }
    fn count(&mut self, list: &str, limit: usize) -> Result<usize> {
        if !self.text(list).is_empty() {
            return Err(invalid(format!("List {list} must use numbered members.")));
        }
        let prefix = format!("{list}.member.");
        let mut seen = BTreeSet::new();
        for rest in self.values.keys().filter_map(|k| k.strip_prefix(&prefix)) {
            let index = rest.split('.').next().unwrap_or_default();
            let i = index
                .parse::<usize>()
                .ok()
                .filter(|n| (1..=9999).contains(n) && n.to_string() == index)
                .ok_or_else(|| invalid(format!("Malformed member index in {list}.")))?;
            seen.insert(i);
        }
        if seen.len() != seen.last().copied().unwrap_or_default() {
            return Err(invalid(format!(
                "List {list} members must be numbered contiguously from 1."
            )));
        }
        if seen.len() > limit {
            return Err(invalid(format!(
                "List {list} accepts at most {limit} members."
            )));
        }
        Ok(seen.len())
    }
    pub(super) fn strings(&mut self, list: &str, limit: usize) -> Result<Vec<String>> {
        (1..=self.count(list, limit)?)
            .map(|i| {
                self.get(&format!("{list}.member.{i}"))
                    .filter(|v| !v.is_empty() && valid_text(v) && v.len() <= 2048)
                    .ok_or_else(|| {
                        invalid(format!("List {list} contains an empty or invalid member."))
                    })
            })
            .collect()
    }
    pub(crate) fn finish(&self) -> Result<()> {
        if let Some(key) = self.values.keys().find(|k| !self.used.contains(*k)) {
            return Err(invalid(format!(
                "Unsupported request field: {}",
                quote(key)
            )));
        }
        Ok(())
    }
    pub(super) fn tags(&mut self) -> Result<Tags> {
        let mut out = Tags::new();
        for i in 1..=self.count("Tags", 50)? {
            let key = self.text(&format!("Tags.member.{i}.Key"));
            let value = self.text(&format!("Tags.member.{i}.Value"));
            if key.is_empty()
                || key.chars().count() > 128
                || value.chars().count() > 256
                || !valid_text(&key)
                || !valid_text(&value)
                || key.to_ascii_lowercase().starts_with("aws:")
            {
                return Err(invalid(
                    "A tag needs a Key of 1 to 128 characters that does not begin with aws: and a Value of at most 256 characters.",
                ));
            }
            if out.insert(key, value).is_some() {
                return Err(err(
                    "DuplicateTagKeys",
                    "A tag key was specified more than once.",
                ));
            }
        }
        Ok(out)
    }
    fn ipv4(&mut self) -> Result<()> {
        if self.get("IpAddressType").is_some_and(|v| v != "ipv4") {
            return Err(config("Only the ipv4 address type is simulated."));
        }
        Ok(())
    }
    pub(super) fn modifying(&mut self) -> Result<()> {
        for key in ["HealthCheckProtocol", "HealthCheckPort"] {
            if self.values.contains_key(key) {
                return Err(config(format!(
                    "The simulator does not change {key} of a target group."
                )));
            }
        }
        for key in [
            "HealthCheckEnabled",
            "HealthCheckPath",
            "HealthCheckIntervalSeconds",
            "HealthCheckTimeoutSeconds",
            "HealthyThresholdCount",
            "UnhealthyThresholdCount",
            "Matcher.HttpCode",
        ] {
            let _ = self.get(key);
        }
        self.finish()
    }
}
fn distinct(ids: &[String], prefix: &str) -> bool {
    ids.iter().enumerate().all(|(i, id)| {
        id.strip_prefix(prefix)
            .is_some_and(|s| matches!(s.len(), 8 | 17) && hex(s))
            && !ids[..i].contains(id)
    })
}
pub(crate) fn load_balancer(f: &mut Form, region: &str) -> Result<LoadBalancer> {
    let name = f.text("Name");
    valid_name(&name, true)?;
    let kind = match f.text("Type").as_str() {
        "" | "application" => "",
        "network" => "network",
        _ => {
            return Err(config(
                "Only application and network load balancers are simulated.",
            ));
        }
    };
    let scheme = f.get("Scheme").unwrap_or_else(|| "internet-facing".into());
    if !matches!(scheme.as_str(), "internet-facing" | "internal") {
        return Err(err(
            "InvalidScheme",
            "Scheme must be internet-facing or internal.",
        ));
    }
    f.ipv4()?;
    let subnets = f.strings("Subnets", 6)?;
    if subnets.len() < 2 && kind != "network" {
        return Err(config(
            "An application load balancer needs at least two subnets.",
        ));
    }
    if !distinct(&subnets, "subnet-") {
        return Err(invalid("Subnets must be distinct subnet-xxxxxxxx IDs."));
    }
    let security_groups = f.strings("SecurityGroups", 5)?;
    if !distinct(&security_groups, "sg-") {
        return Err(invalid("SecurityGroups must be distinct sg-xxxxxxxx IDs."));
    }
    Ok(LoadBalancer {
        region: region.into(),
        kind: kind.into(),
        name,
        scheme,
        subnets,
        security_groups,
        tags: f.tags()?,
        ..Default::default()
    })
}
pub(crate) fn target_group(f: &mut Form, region: &str) -> Result<TargetGroup> {
    let mut tg = TargetGroup {
        region: region.into(),
        name: f.text("Name"),
        ..Default::default()
    };
    valid_name(&tg.name, false)?;
    let ty = f.text("TargetType");
    let defaults = match ty.as_str() {
        "alb" => {
            if f.text("Protocol") != "TCP" {
                return Err(config("A target group of type alb needs Protocol TCP."));
            }
            tg.kind = "alb".into();
            Health {
                enabled: true,
                path: "/".into(),
                matcher: "200-399".into(),
                interval: 30,
                timeout: 6,
                healthy: 5,
                unhealthy: 2,
            }
        }
        "" | "instance" => {
            if f.text("Protocol") != "HTTP" {
                return Err(config(
                    "A target group of type instance needs Protocol HTTP; the simulator has no TLS listener.",
                ));
            }
            if f.get("ProtocolVersion").is_some_and(|s| s != "HTTP1") {
                return Err(config("Only ProtocolVersion HTTP1 is simulated."));
            }
            tg.kind = "instance".into();
            Health {
                enabled: true,
                path: "/".into(),
                matcher: "200".into(),
                interval: 30,
                timeout: 5,
                healthy: 5,
                unhealthy: 2,
            }
        }
        "lambda" => {
            for key in [
                "Protocol",
                "Port",
                "VpcId",
                "ProtocolVersion",
                "HealthCheckProtocol",
                "HealthCheckPort",
                "IpAddressType",
                "TargetControlPort",
            ] {
                if f.values.contains_key(key) {
                    return Err(config(format!("Lambda target groups do not accept {key}.")));
                }
            }
            Health {
                enabled: false,
                path: "/".into(),
                matcher: "200".into(),
                interval: 35,
                timeout: 30,
                healthy: 5,
                unhealthy: 5,
            }
        }
        _ => {
            return Err(config(
                "Only TargetType instance, lambda and alb are simulated; the simulator has no other addresses to reach.",
            ));
        }
    };
    if !tg.kind.is_empty() {
        tg.port = f.integer("Port", 1, 65535)?.ok_or_else(|| {
            invalid(format!(
                "Port is required for a target group of type {}.",
                tg.kind
            ))
        })?;
        tg.vpc_id = f.text("VpcId");
        if tg.vpc_id.is_empty() {
            return Err(invalid(format!(
                "VpcId is required for a target group of type {}.",
                tg.kind
            )));
        }
        if f.get("HealthCheckProtocol").is_some_and(|s| s != "HTTP") {
            return Err(config(
                "Health checks use HTTP; the simulator has no TLS listener.",
            ));
        }
        if f.get("HealthCheckPort").is_some_and(|s| {
            s != "traffic-port" && (tg.kind == "instance" || s != tg.port.to_string())
        }) {
            return Err(config(
                "Health checks use the port of the target (traffic-port).",
            ));
        }
        f.ipv4()?;
    }
    tg.health = health(f, defaults)?;
    tg.tags = f.tags()?;
    Ok(tg)
}
pub(crate) fn matcher(value: &str) -> Result<Vec<(i64, i64)>> {
    let failure =
        || invalid("Matcher HttpCode must be comma-separated codes or ranges between 200 and 499.");
    if value.len() > 64 {
        return Err(failure());
    }
    value
        .split(',')
        .map(|s| {
            let (a, b) = s.split_once('-').unwrap_or((s, s));
            if a.len() != 3 || b.len() != 3 {
                return Err(failure());
            }
            let low = a.parse::<i64>().map_err(|_| failure())?;
            let high = b.parse::<i64>().map_err(|_| failure())?;
            if low < 200 || high > 499 || low > high {
                return Err(failure());
            }
            Ok((low, high))
        })
        .collect()
}
pub(super) fn health(f: &mut Form, mut h: Health) -> Result<Health> {
    h.enabled = f.boolean("HealthCheckEnabled")?.unwrap_or(h.enabled);
    h.path = f.get("HealthCheckPath").unwrap_or(h.path);
    h.interval = f
        .integer("HealthCheckIntervalSeconds", 5, 300)?
        .unwrap_or(h.interval);
    h.timeout = f
        .integer("HealthCheckTimeoutSeconds", 2, 120)?
        .unwrap_or(h.timeout);
    h.healthy = f
        .integer("HealthyThresholdCount", 2, 10)?
        .unwrap_or(h.healthy);
    h.unhealthy = f
        .integer("UnhealthyThresholdCount", 2, 10)?
        .unwrap_or(h.unhealthy);
    h.matcher = f.get("Matcher.HttpCode").unwrap_or(h.matcher);
    if !h.path.starts_with('/') || h.path.len() > 1024 {
        return Err(invalid(
            "HealthCheckPath must start with / and contain at most 1024 characters.",
        ));
    }
    if !h.path.bytes().all(|c| (33..127).contains(&c)) {
        return Err(invalid(
            "HealthCheckPath must be printable ASCII without spaces.",
        ));
    }
    if !(5..=300).contains(&h.interval)
        || !(2..=120).contains(&h.timeout)
        || !(2..=10).contains(&h.healthy)
        || !(2..=10).contains(&h.unhealthy)
    {
        return Err(invalid(
            "Health check interval must be 5-300, timeout 2-120 and thresholds 2-10.",
        ));
    }
    if h.timeout >= h.interval {
        return Err(config(
            "Health check timeout must be smaller than the interval.",
        ));
    }
    matcher(&h.matcher)?;
    Ok(h)
}
