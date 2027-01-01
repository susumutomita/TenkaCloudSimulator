use super::{BTreeMap, parse, target};
const ADD: &str = "AuthorizeSecurityGroupIngress";
const REMOVE: &str = "RevokeSecurityGroupEgress";
fn fields(extra: &[(&str, &str)]) -> super::Fields {
    let mut f = BTreeMap::from([(
        "GroupId".as_bytes().to_vec(),
        vec!["sg-12345678".as_bytes().to_vec()],
    )]);
    for (key, value) in extra {
        f.entry((*key).as_bytes().to_vec())
            .or_default()
            .push((*value).as_bytes().to_vec());
    }
    f
}

#[test]
fn target_checks_shape_and_tags_before_rule_semantics() {
    for (key, value) in [
        ("GroupId", "sg-abcdef01"),
        ("GroupName", "default"),
        ("DryRun", "False"),
        ("IpPermissions.1.FromPort", "bad"),
        ("IpPermissions.2.IpProtocol", "6"),
        ("IpPermissions.01.IpProtocol", "6"),
        ("IpPermissions.1.Groups.1.GroupId", "bad"),
        ("IpPermissions.1.UserIdGroupPairs.1.GroupId", "sg-ffffffff"),
        ("TagSpecification.1.ResourceType", "security-group"),
        ("IpPermissions..IpProtocol", "6"),
    ] {
        assert!(target(ADD, &fields(&[(key, value)])).is_err(), "{key}");
    }
    assert!(target("AuthorizeSecurityGroupEgress", &BTreeMap::new()).is_err());
    let f = fields(&[("IpPermissions.1.IpProtocol", "invalid")]);
    assert_eq!(target(ADD, &f).ok().as_deref(), Some("sg-12345678"));
    assert!(parse(ADD, &f).is_err());
}

#[test]
fn expands_sources_in_fixed_order_and_keeps_tags() {
    let f = fields(&[
        ("IpPermissions.1.IpProtocol", "6"),
        ("IpPermissions.1.FromPort", "0"),
        ("IpPermissions.1.ToPort", "65535"),
        ("IpPermissions.1.Groups.1.GroupId", "sg-12222222"),
        ("IpPermissions.1.Groups.1.UserId", "000000000000"),
        ("IpPermissions.1.Ipv6Ranges.1.CidrIpv6", "2001:0DB8::/64"),
        ("IpPermissions.1.IpRanges.1.CidrIp", "10.0.0.0/8"),
        (
            "IpPermissions.1.PrefixListIds.1.PrefixListId",
            "pl-aabbccdd",
        ),
        ("TagSpecification.1.ResourceType", "security-group-rule"),
        ("TagSpecification.1.Tag.1.Key", "name"),
        ("TagSpecification.1.Tag.1.Value", "test"),
    ]);
    let q = parse("AuthorizeSecurityGroupEgress", &f).ok().unwrap();
    assert_eq!(q.tags["name"], "test");
    assert_eq!(
        q.rules
            .iter()
            .map(|r| r.source.as_str())
            .collect::<Vec<_>>(),
        ["10.0.0.0/8", "2001:db8::/64", "pl-aabbccdd", "sg-12222222"]
    );
    assert!(
        q.rules
            .iter()
            .all(|r| r.egress && r.protocol == "tcp" && r.from == 0 && r.to == 65535)
    );
    let mut duplicate = f;
    duplicate.insert("TagSpecification.1.Tag.2.Key".into(), vec!["name".into()]);
    assert!(target(ADD, &duplicate).is_err());
}

#[test]
fn revoke_ignores_description_and_rejects_mixed_ids() {
    let mut f = fields(&[
        ("IpPermissions.1.IpProtocol", "58"),
        ("IpPermissions.1.Ipv6Ranges.1.CidrIpv6", "::/0"),
        ("IpPermissions.1.Ipv6Ranges.1.Description", "?"),
    ]);
    assert!(parse(ADD, &f).is_err());
    let q = parse(REMOVE, &f).ok().unwrap();
    let r = &q.rules[0];
    assert_eq!(
        (r.protocol.as_str(), r.from, r.to, r.description.as_str()),
        ("icmpv6", -1, -1, "")
    );
    let id = "SecurityGroupRuleId.1";
    let value = "sgr-abcdef12";
    f.insert(id.into(), vec![value.into()]);
    assert!(parse(REMOVE, &f).is_err());
    assert_eq!(
        parse("RevokeSecurityGroupIngress", &fields(&[(id, value)]))
            .ok()
            .unwrap()
            .ids,
        [value]
    );
    assert!(target(REMOVE, &fields(&[(id, "bad")])).is_err());
}

#[test]
fn rejects_non_network_sources_and_out_of_range_ports() {
    for (key, value) in [
        ("IpRanges.1.CidrIp", "10.1.2.3/16"),
        ("Ipv6Ranges.1.CidrIpv6", "::ffff:10.1.2.3/128"),
        ("Groups.1.UserId", "999999999999"),
    ] {
        let key = format!("IpPermissions.1.{key}");
        let f = fields(&[("IpPermissions.1.IpProtocol", "-1"), (&key, value)]);
        assert!(parse(ADD, &f).is_err());
    }
    for (protocol, from, to) in [
        ("17", "2", "1"),
        ("tcp", "1", "65536"),
        ("icmp", "-1", "2"),
        ("01", "1", "2"),
    ] {
        assert!(
            parse(
                ADD,
                &fields(&[
                    ("IpPermissions.1.IpProtocol", protocol),
                    ("IpPermissions.1.FromPort", from),
                    ("IpPermissions.1.ToPort", to),
                    ("IpPermissions.1.IpRanges.1.CidrIp", "0.0.0.0/0")
                ])
            )
            .is_err()
        );
    }
}

#[test]
fn octets_preserve_duplicate_precedence_and_literal_replacement_characters() {
    use super::super::fields;
    let twice = fields(b"GroupId=sg-12345678&GroupId=%FF");
    assert_eq!(
        target(ADD, &twice).unwrap_err().message,
        "Parameter GroupId must appear once."
    );
    let invalid = fields(b"GroupId=sg-12345678&IpPermissions.1.IpProtocol=%FF");
    assert!(
        target(ADD, &invalid)
            .unwrap_err()
            .message
            .contains("XML 1.0")
    );
    let valid = fields(b"GroupId=sg-12345678&IpPermissions.1.IpProtocol=%EF%BF%BD");
    assert!(target(ADD, &valid).is_ok());
}
