use super::*;
use tenka_sim_aws_catalog::value::Failure;

fn fields(json: serde_json::Value) -> Fields {
    attach::document(&json).unwrap()
}
fn row(kind: Kind, name: &str, zone: &str, path: &str) -> Row {
    let document = fields(serde_json::json!({"location": {"availabilityZone": zone}}));
    let mut row = new(kind, name, document, Vec::new());
    row.path = path.into();
    row
}
fn message(result: std::result::Result<(), Failure>) -> String {
    result.map_or_else(|failure| failure.fault.message, |()| String::new())
}

#[test]
fn an_instance_takes_fifteen_disks_of_its_zone_and_one_address() {
    let host = row(Kind::Instance, "web", "us-east-1a", "");
    let disk = row(Kind::Disk, "data", "us-east-1a", "");
    let mut attached: Vec<_> = (0..14)
        .map(|n| row(Kind::Disk, "other", "us-east-1a", &format!("/dev/{n}")))
        .collect();
    attached.push(row(Kind::StaticIp, "ip", "", ""));
    assert_eq!(message(rules::room(&disk, &host, &attached, "/dev/x")), "");
    assert!(message(rules::room(&disk, &host, &attached, "/dev/3")).contains("is used by"));
    let far = row(Kind::Disk, "far", "us-east-1b", "");
    assert!(message(rules::room(&far, &host, &attached, "/dev/x")).contains("same Availability"));
    let address = row(Kind::StaticIp, "ip2", "", "");
    assert!(message(rules::room(&address, &host, &attached, "")).contains("at most one"));
    attached.push(row(Kind::Disk, "last", "us-east-1a", "/dev/y"));
    assert!(message(rules::room(&disk, &host, &attached, "/dev/x")).contains("already has 15"));
    assert_eq!(message(rules::attached_space(20_000)), "");
    assert_ne!(message(rules::attached_space(20_001)), "");
}

#[test]
fn a_tag_replaces_the_value_of_its_key_and_fifty_are_the_limit() {
    let tag = |key: &str, value: &str| {
        Raw::Object(fields(serde_json::json!({"key": key, "value": value})))
    };
    let stored: Vec<_> = (0..50).map(|n| tag(&format!("k{n}"), "old")).collect();
    let added = Raw::Array(vec![tag("k7", "new")]);
    let tags = rules::tagged(Some(&added), stored.clone()).unwrap();
    assert_eq!((tags.len(), &tags[7]), (50, &tag("k7", "new")));
    let added = Raw::Array(vec![tag("k50", "")]);
    assert!(rules::tagged(Some(&added), stored).is_err());
}

#[test]
fn the_lowest_free_address_of_the_block_is_used() {
    let used = ["203.0.113.1", "203.0.113.3"].map(String::from).into();
    assert_eq!(rules::free_address(&used), "203.0.113.2");
}
