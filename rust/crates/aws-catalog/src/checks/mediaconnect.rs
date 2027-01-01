//! Gateway records contain CIDR strings only. No address is contacted.
use super::{Failure, Fault, Fields};
use crate::raw::Raw;
use std::net::Ipv4Addr;

fn ipv4_cidr(value: &Raw) -> bool {
    let Raw::String(text) = value else {
        return false;
    };
    let Some((address, prefix)) = text.split_once('/') else {
        return false;
    };
    // Match Go net.ParseCIDR with a 32-bit mask. Keep the original host bits.
    address.parse::<Ipv4Addr>().is_ok()
        && prefix.bytes().all(|b| b.is_ascii_digit())
        && prefix.parse::<u8>().is_ok_and(|bits| bits <= 32)
}

fn bad_request(message: &str) -> Failure {
    Failure {
        fault: Fault::invalid(message),
        code: Some("BadRequestException".into()),
        fields: Fields::new(),
    }
}

pub(crate) const HOOKS: &[crate::attach::Attachment] = &[
    (
        "mediaconnect.TagResource.check",
        crate::attach::Hook::Check(tags),
    ),
    (
        "mediaconnect.TagGlobalResource.check",
        crate::attach::Hook::Check(tags),
    ),
];

fn tags(input: &mut Fields) -> Result<(), Failure> {
    if let Some(Raw::Object(tags)) = input.get("Tags")
        && tags.keys().any(|key| {
            key.is_empty()
                || key
                    .get(..4)
                    .is_some_and(|prefix| prefix.eq_ignore_ascii_case("aws:"))
        })
    {
        return Err(bad_request(
            "Tags keys must be non-empty and must not start with the reserved prefix aws:.",
        ));
    }
    Ok(())
}

pub(super) fn gateway(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Array(blocks)) = input.get("EgressCidrBlocks")
        && !blocks.iter().all(ipv4_cidr)
    {
        return Err(bad_request("EgressCidrBlocks must be IPv4 CIDR ranges."));
    }
    if let Some(Raw::Array(networks)) = input.get("Networks") {
        for network in networks {
            if !matches!(network, Raw::Object(fields) if fields.get("CidrBlock").is_some_and(ipv4_cidr))
            {
                return Err(bad_request(
                    "Network CidrBlock values must be IPv4 CIDR ranges.",
                ));
            }
        }
    }
    Ok(())
}

#[cfg(all(test, any(feature = "service-mediaconnect", feature = "all-services")))]
#[test]
fn gateway_metadata_uses_the_declared_create_check() {
    let service = crate::load("mediaconnect").unwrap();
    for name in ["CreateGateway", "DescribeGateway", "ListGateways"] {
        assert!(super::supported(&service, name), "{name}");
    }
    assert!(!super::supported(&service, "CreateRouterNetworkInterface"));
    let crate::Route::Declared { spec, .. } = service.route("CreateGateway") else {
        panic!()
    };
    let validate = super::validator(&service, spec).unwrap();
    let fields=crate::raw::json_object(br#"{"Name":"ground","EgressCidrBlocks":["192.0.2.0/24","192.0.2.8/32"],"Networks":[{"Name":"lan","CidrBlock":"198.51.100.0/24"}]}"#).unwrap();
    validate(&fields).unwrap();
}
