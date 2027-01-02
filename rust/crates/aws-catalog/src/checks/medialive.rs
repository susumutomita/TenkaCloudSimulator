//! MediaLive network descriptions store local metadata only.
use super::{Failure, Fault, Fields};
use crate::raw::Raw;
use std::net::Ipv4Addr;

fn has_ipv4_range(item: &Raw) -> bool {
    let Raw::Object(rule) = item else {
        return false;
    };
    let Some(Raw::String(cidr)) = rule.get("Cidr") else {
        return false;
    };
    let Some((ip, bits)) = cidr.split_once('/') else {
        return false;
    };
    ip.parse::<Ipv4Addr>().is_ok()
        && bits.bytes().all(|b| b.is_ascii_digit())
        && bits.parse::<u8>().is_ok_and(|n| n <= 32)
}

pub(super) fn network(input: &Fields) -> Result<(), Failure> {
    for (key, label) in [("IpPools", "IP pools"), ("Routes", "Routes")] {
        if let Some(Raw::Array(entries)) = input.get(key)
            && !entries.iter().all(has_ipv4_range)
        {
            return Err(Failure {
                fault: Fault::invalid(format!("{label} must be IPv4 CIDR ranges.")),
                code: Some("BadRequestException".into()),
                fields: Fields::new(),
            });
        }
    }
    Ok(())
}

pub(super) fn tags(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Object(tags)) = input.get("Tags")
        && tags.keys().any(|key| {
            key.as_bytes()
                .get(..4)
                .is_some_and(|prefix| prefix.eq_ignore_ascii_case(b"aws:"))
        })
    {
        return Err(Failure {
            fault: Fault::invalid("Tag keys may not start with the reserved prefix aws:."),
            code: Some("BadRequestException".into()),
            fields: Fields::new(),
        });
    }
    Ok(())
}

#[cfg(all(test, any(feature = "service-medialive", feature = "all-services")))]
#[test]
fn network_creation_keeps_pool_and_route_metadata() {
    let service = crate::load("medialive").unwrap();
    for name in ["CreateNetwork", "DescribeNetwork", "ListNetworks"] {
        assert!(super::supported(&service, name), "{name}");
    }
    assert!(!super::supported(&service, "CreateChannel"));
    let crate::Route::Declared { spec, .. } = service.route("CreateNetwork") else {
        panic!()
    };
    let fields = crate::raw::json_object(
        br#"{
        "Name":"site",
        "IpPools":[{"Cidr":"192.0.2.0/24"}],
        "Routes":[{"Cidr":"198.51.100.0/24","Gateway":"192.0.2.1"}]
    }"#,
    )
    .unwrap();
    super::validator(&service, spec).unwrap()(&fields).unwrap();
}
