//! What Azure documents for the SKUs of VPN gateways.

/// The autonomous system number of a gateway without one.
pub const DEFAULT_ASN: i64 = 65515;

/// The SKU without the mark of availability zones, which changes nothing else.
fn plain(sku: &str) -> &str {
    sku.strip_suffix("AZ").unwrap_or(sku)
}

/// The generations of a SKU, of which the first is the default, or none for an
/// unknown SKU.
pub fn generations(sku: &str) -> Option<&'static [&'static str]> {
    Some(match (plain(sku), sku) {
        ("Basic", "Basic") | ("VpnGw1", _) => &["Generation1"],
        ("VpnGw2" | "VpnGw3", _) => &["Generation1", "Generation2"],
        ("VpnGw4" | "VpnGw5", _) => &["Generation2"],
        _ => return None,
    })
}

/// Whether Azure needs another gateway for a change of the SKU.
pub fn replaced(before: &str, sku: &str) -> bool {
    (before == "Basic") != (sku == "Basic") || before.ends_with("AZ") && !sku.ends_with("AZ")
}

/// The most connections of one gateway.
pub fn tunnels(sku: &str) -> usize {
    match plain(sku) {
        "Basic" => 10,
        "VpnGw4" | "VpnGw5" => 100,
        _ => 30,
    }
}

/// The protocols of a gateway, of which the first is the default.
pub fn protocols(route_based: bool, sku: &str) -> &'static [&'static str] {
    match (route_based, sku) {
        (false, _) => &["IKEv1"],
        (true, "Basic") => &["IKEv2"],
        (true, _) => &["IKEv2", "IKEv1"],
    }
}

/// Whether Azure or IANA reserves an autonomous system number.
pub fn reserved_asn(asn: i64) -> bool {
    matches!(
        asn,
        0 | 8074
            | 8075
            | 12076
            | 23456
            | 64496..=64511
            | 65515
            | 65517..=65520
            | 65535..=65551
            | 4_294_967_295
    )
}

/// Whether a text can be the host name of another site.
pub fn site_name(host: &str) -> bool {
    (1..=253).contains(&host.len())
        && host
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'-' | b'_'))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn skus_have_documented_limits() {
        assert_eq!(generations("VpnGw2AZ").unwrap().len(), 2);
        for sku in ["BasicAZ", "VpnGw6", "", "ErGw1AZ"] {
            assert!(generations(sku).is_none(), "{sku}");
        }
        assert_eq!(
            [tunnels("Basic"), tunnels("VpnGw5AZ"), tunnels("VpnGw1")],
            [10, 100, 30]
        );
        assert!(replaced("Basic", "VpnGw1") && replaced("VpnGw1AZ", "VpnGw1"));
        assert!(!replaced("VpnGw1", "VpnGw2AZ"));
        assert!(reserved_asn(DEFAULT_ASN) && !reserved_asn(65516) && !reserved_asn(65010));
        assert!(site_name("vpn.example.com") && !site_name("") && !site_name("a/b"));
    }
}
