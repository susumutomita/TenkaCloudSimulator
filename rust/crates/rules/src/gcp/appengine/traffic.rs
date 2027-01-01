//! Which version answers a request: the name of its host, and the split of the
//! traffic of a service.
use super::{location, valid_id};
use alloc::{collections::BTreeMap, format, string::String};
use core::net::IpAddr;

/// Shares of traffic are kept in thousandths.
pub const UNITS: i64 = 1000;
pub type Shares = BTreeMap<String, i64>;

/// What a host names. Without a version, the split of the service decides.
#[derive(Debug, PartialEq, Eq)]
pub enum Named {
    Service(String),
    Version(String, String),
    /// A service, or else a version of the default service.
    Either(String),
}

/// Reads PROJECT, SERVICE-dot-PROJECT or VERSION-dot-SERVICE-dot-PROJECT in
/// .appspot.com, with or without the region of the application.
pub fn host(host: &str, project: &str, location_id: &str) -> Option<Named> {
    let host = host.to_lowercase();
    let name = host.strip_suffix(".appspot.com")?;
    let region = location(location_id).map_or("", |l| l.region_id);
    let name = name.strip_suffix(&format!(".{region}.r")).unwrap_or(name);
    let mut parts = name.rsplit("-dot-");
    if parts.next() != Some(project) {
        return None;
    }
    match (parts.next(), parts.next(), parts.next()) {
        (None, ..) => Some(Named::Service("default".into())),
        (Some(one), None, _) => Some(Named::Either(one.into())),
        (Some(service), Some(version), None) => {
            Some(Named::Version(service.into(), version.into()))
        }
        _ => None,
    }
}

/// The host of a service, a version or the application.
pub fn hostname(project: &str, location_id: &str, service: &str, version: &str) -> String {
    let region = location(location_id).map_or("", |l| l.region_id);
    let service = if service.is_empty() && !version.is_empty() {
        "default"
    } else {
        service
    };
    let mut host = format!("{project}.{region}.r.appspot.com");
    for part in [service, version] {
        if !part.is_empty() {
            host = format!("{part}-dot-{host}");
        }
    }
    host
}

/// Reads the fractions of a split. Those by IP have at most two decimal places
/// and the others three, and together they are exactly 1.
pub fn shares(by: &str, fractions: &BTreeMap<String, f64>) -> Result<Shares, &'static str> {
    if fractions.is_empty() {
        return Err("split.allocations must name at least one version.");
    }
    let (step, refusal) = if matches!(by, "" | "IP") {
        (
            10,
            "Each allocation must be in (0, 1] with at most two decimal places for IP splits.",
        )
    } else {
        (
            1,
            "Each allocation must be in (0, 1] with at most three decimal places.",
        )
    };
    let mut out = Shares::new();
    for (version, &fraction) in fractions {
        let exact = fraction * UNITS as f64;
        let units = (exact + 0.5) as i64;
        if !(fraction > 0.0 && fraction <= 1.0)
            || (units as f64 - exact).abs() > 1e-6
            || units % step != 0
        {
            return Err(refusal);
        }
        out.insert(version.clone(), units);
    }
    if out.values().sum::<i64>() != UNITS {
        return Err("split.allocations must add up to 1.");
    }
    Ok(out)
}

/// The name of a split in the state, where the unspecified one is empty.
pub fn sharding(by: &str) -> Result<&str, &'static str> {
    match by {
        "UNSPECIFIED" => Ok(""),
        "" | "IP" | "COOKIE" | "RANDOM" => Ok(by),
        _ => Err("split.shardBy must be UNSPECIFIED, IP, COOKIE or RANDOM."),
    }
}

/// The point of a client in the split by IP: FNV-1a of the service and the
/// address, so that a client stays at its version.
pub fn point(service: &str, client: IpAddr) -> i64 {
    let mut hash = 0xcbf2_9ce4_8422_2325_u64;
    for byte in format!("{service}|{client}").bytes() {
        hash = (hash ^ u64::from(byte)).wrapping_mul(0x0100_0000_01b3);
    }
    (hash % UNITS as u64) as i64
}

/// The point that a GOOGAPPUID cookie holds.
pub fn kept(cookie: &str) -> Option<i64> {
    cookie.parse().ok().filter(|n| (0..UNITS).contains(n))
}

/// The version at a point, in the order of the IDs.
pub fn pick(shares: &Shares, mut point: i64) -> &str {
    for (version, share) in shares {
        point -= share;
        if point < 0 {
            return version;
        }
    }
    ""
}

pub fn valid_service(id: &str) -> bool {
    valid_id(id) && !id.contains("-dot-")
}

/// "default", "latest" and what begins with "ah-" are reserved.
pub fn valid_version(id: &str) -> bool {
    valid_service(id) && !matches!(id, "default" | "latest") && !id.starts_with("ah-")
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::borrow::ToOwned;

    #[test]
    fn a_host_names_a_service_or_a_version() {
        let named = |text| host(text, "demo", "us-central");
        let version = |s: &str, v: &str| Some(Named::Version(s.to_owned(), v.to_owned()));
        assert_eq!(
            named("demo.appspot.com"),
            Some(Named::Service("default".into()))
        );
        assert_eq!(
            named("API-dot-demo.uc.r.appspot.com"),
            Some(Named::Either("api".into()))
        );
        assert_eq!(
            named("v1-dot-api-dot-demo.appspot.com"),
            version("api", "v1")
        );
        for other in [
            "demo.example.com",
            "x.appspot.com",
            "demo.ew.r.appspot.com",
            "a-dot-b-dot-c-dot-demo.appspot.com",
        ] {
            assert_eq!(named(other), None, "{other}");
        }
        assert_eq!(
            hostname("demo", "us-east1", "", "v1"),
            "v1-dot-default-dot-demo.ue.r.appspot.com"
        );
        assert_eq!(
            hostname("demo", "us-east1", "api", ""),
            "api-dot-demo.ue.r.appspot.com"
        );
    }

    #[test]
    fn a_split_is_exact_and_maps_every_point() {
        let given =
            |pairs: &[(&str, f64)]| pairs.iter().map(|(v, f)| ((*v).to_owned(), *f)).collect();
        let halves = shares("COOKIE", &given(&[("b", 0.701), ("a", 0.299)])).unwrap();
        assert_eq!(pick(&halves, 298), "a");
        assert_eq!(pick(&halves, 299), "b");
        assert_eq!(pick(&halves, 999), "b");
        assert!(shares("IP", &given(&[("a", 0.299), ("b", 0.701)])).is_err());
        assert!(shares("", &given(&[("a", 0.5)])).is_err());
        assert!(shares("", &given(&[("a", 1.0), ("b", -0.0)])).is_err());
        assert!(shares("", &given(&[])).is_err());
        assert_eq!(kept("999"), Some(999));
        assert_eq!(kept("1000").or(kept("x")).or(kept("-1")), None);
        // The value that Go's hash/fnv gives.
        assert_eq!(point("default", "127.0.0.1".parse().unwrap()), 899);
    }
}
