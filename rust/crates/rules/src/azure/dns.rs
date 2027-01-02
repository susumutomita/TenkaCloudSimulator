//! Names and texts of DNS zones and their record sets.

/// The names are in the reserved top-level domain `invalid`, so that no
/// delegation can point to a server of Azure or of anyone else.
pub const NAME_SERVERS: [&str; 4] = [
    "ns1.tenkacloud.invalid.",
    "ns2.tenkacloud.invalid.",
    "ns3.tenkacloud.invalid.",
    "ns4.tenkacloud.invalid.",
];

/// The private zone names that Azure documents as blocked from creation.
const RESERVED: &[&str] = &[
    "azclient.ms",
    "azclient.us",
    "azclient.cn",
    "azure.com",
    "azure.us",
    "azure.cn",
    "cloudapp.net",
    "usgovcloudapp.net",
    "chinacloudapp.cn",
    "core.windows.net",
    "core.usgovcloudapi.net",
    "core.chinacloudapi.cn",
    "microsoft.com",
    "microsoft.us",
    "microsoft.cn",
    "msidentity.com",
    "msidentity.us",
    "msidentity.cn",
    "trafficmanager.net",
    "usgovtrafficmanager.net",
    "trafficmanager.cn",
    "windows.net",
    "usgovcloudapi.net",
    "chinacloudapi.cn",
];

pub fn reserved(zone: &str) -> bool {
    RESERVED.iter().any(|name| name.eq_ignore_ascii_case(zone))
}

/// Whether a zone name has at most 63 characters and 34 labels.
pub fn zone_fits(name: &str) -> bool {
    name.len() <= 63 && name.split('.').count() <= 34
}

fn labels_fit(name: &str) -> bool {
    name.split('.').all(|label| label.len() <= 63)
}

/// Whether the name of a record set has at most 253 characters with its zone.
pub fn record_fits(name: &str, zone: &str) -> bool {
    name.len() + zone.len() < 253 && labels_fit(name)
}

/// Whether a name starts with a service and a protocol, such as `_sip._tcp`.
pub fn service(name: &str) -> bool {
    let labels = || name.split('.').take(2);
    labels().count() == 2 && labels().all(|label| label.len() > 1 && label.starts_with('_'))
}

/// Whether a text is a domain name of at most this length, which may end with
/// the dot of the root.
pub fn domain(text: &str, longest: usize) -> bool {
    let word = |label: &str| {
        !label.is_empty()
            && label
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
    };
    text.len() <= longest
        && labels_fit(text)
        && text.strip_suffix('.').unwrap_or(text).split('.').all(word)
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::string::String;

    #[test]
    fn names_have_bounded_labels() {
        for name in ["example.com", "example.com.", "a", "_sip._tcp", "a-b_c.d"] {
            assert!(domain(name, 254), "{name}");
        }
        for name in ["", ".", "a..b", "a b", ".a", "a.b..", "*.a"] {
            assert!(!domain(name, 254), "{name}");
        }
        let long = String::from_utf8(alloc::vec![b'a'; 64]).unwrap();
        assert!(!domain(&long, 254) && domain(&long[1..], 254) && !domain(&long[1..], 62));
        assert!(record_fits("www", "example.com") && !record_fits(&long, "example.com"));
        assert!(!zone_fits(&long) && zone_fits("example.com"));
        assert!(service("_sip._tcp") && service("_sip._tcp.www"));
        assert!(!service("_sip") && !service("_._tcp") && !service("sip._tcp"));
        assert!(reserved("Azure.com") && !reserved("my.azure.com"));
    }
}
