use super::{Failure, Fields, Raw, VM, refusal, string};
use std::net::Ipv4Addr;
type Result<T = ()> = std::result::Result<T, Failure>;
pub(super) fn invalid(msg: impl Into<String>) -> Failure {
    let mut f = refusal("validation", "ValidationException", msg.into());
    f.fields
        .insert("reason".into(), Raw::String("fieldValidationFailed".into()));
    f
}
pub(in crate::table) fn display_name(input: &Fields) -> Result {
    let Some(Raw::String(name)) = input.get("displayName") else {
        return Ok(());
    };
    if !name.starts_with(|c: char| c.is_ascii_alphabetic() || c == '_')
        || name.contains("--")
        || !name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_-".contains(&b))
    {
        return Err(invalid(
            "displayName must begin with a letter or underscore, hold only letters, digits, underscores and hyphens, and not contain two consecutive hyphens.",
        ));
    }
    Ok(())
}
pub(in crate::table) fn infrastructure(input: &Fields) -> Result {
    display_name(input)?;
    if !input.contains_key("availabilityZone") && !input.contains_key("availabilityZoneId") {
        return Err(invalid("Specify availabilityZone or availabilityZoneId."));
    }
    Ok(())
}

struct Block(u32, u32);
impl Block {
    fn new(ip: Ipv4Addr, prefix: u32) -> Self {
        let mask = u32::MAX << (32 - prefix);
        Self(u32::from(ip) & mask, mask)
    }
    fn parse(input: &Fields, key: &str, max: u32) -> Result<Self> {
        let syntax = || invalid(format!("{key} must be a CIDR block."));
        let (ip, n) = string(input, key).split_once('/').ok_or_else(syntax)?;
        let ip = ip.parse::<std::net::IpAddr>().map_err(|_| syntax())?;
        if !n.bytes().all(|b| b.is_ascii_digit()) {
            return Err(syntax());
        }
        let n = n.parse::<u32>().map_err(|_| syntax())?;
        if n > if ip.is_ipv4() { 32 } else { 128 } {
            return Err(syntax());
        }
        match ip {
            std::net::IpAddr::V4(v) if (16..=max).contains(&n) => Ok(Self::new(v, n)),
            _ => Err(invalid(format!(
                "{key} must be an IPv4 range from /16 to /{max}."
            ))),
        }
    }
    fn overlaps(&self, other: &Self) -> bool {
        (self.0 ^ other.0) & self.1 & other.1 == 0
    }
}

pub(in crate::table) fn network(input: &Fields) -> Result {
    infrastructure(input)?;
    let client = Block::parse(input, "clientSubnetCidr", 27)?;
    let mut blocks = vec![client];
    if input.contains_key("backupSubnetCidr") {
        let backup = Block::parse(input, "backupSubnetCidr", 28)?;
        if blocks[0].overlaps(&backup) {
            return Err(invalid(
                "The client and backup subnet CIDR ranges must not overlap.",
            ));
        }
        blocks.push(backup);
    }
    for (ip, bits) in [
        ([100, 106, 0, 0], 16),
        ([100, 107, 0, 0], 16),
        ([169, 254, 0, 0], 16),
        ([224, 0, 0, 0], 4),
        ([240, 0, 0, 0], 4),
    ] {
        let reserved = Block::new(ip.into(), bits);
        if blocks.iter().any(|b| reserved.overlaps(b)) {
            return Err(invalid(
                "Subnet CIDR ranges must not use the ranges reserved by OCI.",
            ));
        }
    }
    Ok(())
}

fn clean(text: &str, path: &str) -> Result {
    if text.bytes().any(|b| b.is_ascii_control()) {
        return Err(invalid(format!(
            "{path} must not contain control characters."
        )));
    }
    Ok(())
}
fn fields(input: &Fields, path: &str) -> Result {
    for (key, item) in input {
        clean(key, &format!("{path} key"))?;
        check(item, &format!("{path}.{key}"))?;
    }
    Ok(())
}
fn check(item: &Raw, path: &str) -> Result {
    match item {
        Raw::String(s) => clean(s, path)?,
        Raw::Object(o) => fields(o, path)?,
        Raw::Array(a) => {
            for (i, v) in a.iter().enumerate() {
                check(v, &format!("{path}[{i}]"))?
            }
        }
        _ => {}
    }
    Ok(())
}
pub(super) fn cluster(kind: &str, input: &Fields) -> Result {
    fields(input, "input")?;
    display_name(input)?;
    if input.contains_key("dbServers") {
        return Err(invalid(
            "dbServers cannot be used: the simulator has no Exadata database servers.",
        ));
    }
    if kind == VM {
        let hostname = string(input, "hostname").to_lowercase();
        if matches!(hostname.as_str(), "localhost" | "hostname") || hostname.contains("-version") {
            return Err(invalid(
                "hostname can't be localhost or hostname and can't contain -version.",
            ));
        }
        if let Some(Raw::Number(n)) = input.get("scanListenerPortTcp")
            && matches!(
                n.as_str(),
                "2484" | "6100" | "6200" | "7060" | "7070" | "7085" | "7879"
            )
        {
            return Err(invalid(format!(
                "scanListenerPortTcp {n} is reserved; use 1024-8999 except 2484, 6100, 6200, 7060, 7070, 7085 and 7879."
            )));
        }
    }
    Ok(())
}
