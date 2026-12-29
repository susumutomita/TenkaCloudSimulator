use super::*;

fn query(op: &str, raw: &str) -> Result<Query> {
    let mut fields = BTreeMap::<_, Vec<_>>::new();
    for (key, value) in form_urlencoded::parse(raw.as_bytes()) {
        fields
            .entry(key.into_owned())
            .or_default()
            .push(value.into_owned());
    }
    parse(op, parameters(op).unwrap(), &fields, raw.as_bytes())
}

#[test]
fn volume_admission_checks_the_original_bytes_and_tag_indices() {
    for bad in [
        "Size=0",
        "Size=2147483648",
        "Size=2&Size=2",
        "Encrypted=true",
        "ClientToken=%FF",
        "TagSpecification.1.Tag.1.Key=name",
        "TagSpecification.1.ResourceType=volume&TagSpecification.1.Tag.2.Key=name",
    ] {
        assert!(
            query(
                "CreateVolume",
                &format!("AvailabilityZone=us-west-2a&{bad}")
            )
            .is_err(),
            "{bad}"
        );
    }
    let q=query("CreateVolume","AvailabilityZone=us-west-2a&Size=5&TagSpecification.1.ResourceType=volume&TagSpecification.1.Tag.1.Key=name&TagSpecification.1.Tag.1.Value=%EF%BF%BD").unwrap();
    assert_eq!(q.tags["name"], "\u{fffd}");
}

#[test]
fn snapshot_pages_bind_filters_region_owners_and_expiry() {
    let op = "DescribeSnapshots";
    let q = query(
        op,
        "Owner.1=self&Filter.1.Name=status&Filter.1.Value.1=completed",
    )
    .unwrap();
    let token = super::super::cursor(
        &crate::parameters::wire::encode(&[
            op,
            "us-east-1",
            "self",
            "filter",
            "status",
            "completed",
        ]),
        1,
        1000,
    );
    let key = format!(
        "NextToken={}",
        form_urlencoded::byte_serialize(token.as_bytes()).collect::<String>()
    );
    let run = |q: &Query, r, t| q.page::<ebs::Snapshot>(op, r, t, vec![]);
    let mut bound = q;
    bound.fields.insert("NextToken".into(), token);
    assert!(run(&bound, "us-east-1", 999_000).is_ok());
    assert!(run(&bound, "us-east-2", 999_000).is_err());
    assert!(run(&bound, "us-east-1", 1_001_000).is_err());
    assert!(run(&query(op, &key).unwrap(), "us-east-1", 999_000).is_err());
    assert!(query(op, "SnapshotId.1=snap-00112233&MaxResults=5").is_err());
}
