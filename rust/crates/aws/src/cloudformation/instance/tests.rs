use super::*;
use crate::cfn::records;
use serde_json::json;
use tenka_sim_core::policy::{Identities, Policy};

fn stack() -> Record {
    Record {
        name: "sample".into(),
        id: "abc".into(),
        region: "us-east-1".into(),
        ..Default::default()
    }
}

fn instance() -> Resource {
    Resource {
        logical_id: "VM".into(),
        physical_id: "i-0123456789abcdef0".into(),
        kind: KIND.into(),
        properties: json!({
            "ImageId":"ami-pinned",
            "InstanceType":"t3.small",
            "IamInstanceProfile":"local-profile",
            "SubnetId":"subnet-local",
            "SecurityGroupIds":["sg-local"],
            "UserData":"YQ=="
        }),
        ..Default::default()
    }
}

fn interface_props() -> Value {
    let mut p = instance().properties;
    let fields = p.as_object_mut().unwrap();
    fields.remove("SubnetId");
    fields.remove("SecurityGroupIds");
    p["NetworkInterfaces"] = json!([{"DeviceIndex":0,"DeleteOnTermination":"true",
        "SubnetId":"subnet-local","GroupSet":["sg-local"],"AssociatePublicIpAddress":true}]);
    p
}

#[test]
fn normalizes_interface_before_assigning_a_stack_specific_dns_name() {
    let mut p = interface_props();
    let mut attrs = BTreeMap::new();
    let id = compile(&stack(), "VM", &mut p, &mut attrs).unwrap();
    assert_eq!(id, "i-8f2c86b459ce0f3fb");
    assert_eq!(
        attrs["VM.PublicDnsName"],
        "i-8f2c86b459ce0f3fb.simulator.invalid"
    );
    assert_eq!(
        p["NetworkInterfaces"],
        json!([{"AssociatePublicIpAddress":true}])
    );
    assert_eq!(p["SubnetId"], "subnet-local");
    assert_eq!(p["SecurityGroupIds"], json!(["sg-local"]));

    let mut p = interface_props();
    let nic = p["NetworkInterfaces"][0].as_object_mut().unwrap();
    nic.remove(PUBLIC);
    nic.insert("DeviceIndex".into(), json!("0"));
    nic.insert("DeleteOnTermination".into(), json!(true));
    assert_eq!(compile(&stack(), "VM", &mut p, &mut attrs).unwrap(), id);
    assert_eq!(p["NetworkInterfaces"], json!([{}]));
}

#[test]
fn malformed_interface_does_not_publish_an_attribute() {
    for (key, value) in [
        ("DeviceIndex", json!(1)),
        ("NetworkInterfaceId", json!("eni-external")),
        ("DeleteOnTermination", json!(false)),
        (PUBLIC, json!("yes")),
        ("GroupSet", json!([])),
    ] {
        let mut p = interface_props();
        p["NetworkInterfaces"][0][key] = value;
        let mut attrs = BTreeMap::new();
        assert!(compile(&stack(), "VM", &mut p, &mut attrs).is_err());
        assert!(attrs.is_empty());
    }
    for key in ["SubnetId", "SecurityGroupIds"] {
        let mut p = interface_props();
        p[key] = Value::Null;
        assert_eq!(
            interface(&mut p).unwrap_err().1,
            format!("an instance has either NetworkInterfaces or {key}")
        );
    }
    let mut p = interface_props();
    p["NetworkInterfaces"][0]
        .as_object_mut()
        .unwrap()
        .remove("DeviceIndex");
    assert_eq!(
        interface(&mut p).unwrap_err().1,
        "NetworkInterfaces requires DeviceIndex"
    );
}

#[test]
fn metadata_requires_supported_options_and_whole_hops() {
    assert_eq!(metadata_hops(&json!({})).unwrap(), 2);
    for (opts, expected) in [
        (json!({}), 2),
        (
            json!({"HttpTokens":"required","HttpEndpoint":"enabled","HttpPutResponseHopLimit":1}),
            1,
        ),
        (
            json!({"HttpProtocolIpv6":"disabled","InstanceMetadataTags":"disabled","HttpPutResponseHopLimit":"64"}),
            64,
        ),
    ] {
        assert_eq!(
            metadata_hops(&json!({"MetadataOptions":opts})).unwrap(),
            expected
        );
    }
    for opts in [
        Value::Null,
        json!({"HttpPutResponseHopLimit":0}),
        json!({"HttpPutResponseHopLimit":65}),
        json!({"HttpPutResponseHopLimit":"+1"}),
        json!({"HttpPutResponseHopLimit":1.5}),
        json!({"HttpTokens":"optional"}),
        json!({"HttpEndpoint":"disabled"}),
        json!({"InstanceMetadataTags":"enabled"}),
        json!({"Other":"x"}),
    ] {
        assert!(metadata_hops(&json!({"MetadataOptions":opts})).is_err());
    }
}

#[test]
fn template_limits_are_checked_before_registration() {
    assert_eq!(user_data("Y\r\nQ==").unwrap(), b"a");
    for encoded in ["Y Q==", "YR==", "YQ", "YQ==="] {
        assert!(user_data(encoded).is_err());
    }
    assert_eq!(
        user_data(&STANDARD.encode(vec![1; 16384])).unwrap().len(),
        16384
    );
    assert!(user_data(&STANDARD.encode(vec![1; 16385])).is_err());
    for (key, value, reason) in [
        (
            "KeyName",
            json!("key"),
            "unsupported EC2 instance property KeyName",
        ),
        ("UserData", json!(""), "instance requires UserData"),
        (
            "SecurityGroupIds",
            json!(["a", "a"]),
            "invalid instance security group",
        ),
        (
            "SecurityGroupIds",
            json!(["a", "b", "c", "d", "e", "f"]),
            "invalid instance security groups",
        ),
        (
            "Tags",
            json!([{"Key":"aws:test","Value":""}]),
            "invalid network tag",
        ),
    ] {
        let mut p = instance().properties;
        p[key] = value;
        assert_eq!(
            compile(&stack(), "VM", &mut p, &mut BTreeMap::new())
                .unwrap_err()
                .1,
            reason
        );
    }
    assert_eq!(memory("t3.micro").unwrap(), 1024);
    assert_eq!(memory("t3.small").unwrap(), 2048);
    assert_eq!(memory("t3.medium").unwrap(), 4096);
    assert!(memory("t3.large").is_err());
}

#[test]
fn each_run_target_is_authorized_and_delete_requires_only_the_instance() {
    let mut record = stack();
    record.resources.push(Resource {
        kind: iam::PROFILE.into(),
        physical_id: "local-profile".into(),
        native_iam: Some(json!({"RoleName":"local-role"})),
        ..Default::default()
    });
    let mut r = instance();
    r.properties["Tags"] = json!([{"Key":"team","Value":"demo"}]);
    let required = [
        ("iam:PassRole", "arn:aws:iam::000000000000:role/local-role"),
        (
            "ec2:RunInstances",
            "arn:aws:ec2:us-east-1:000000000000:instance/i-0123456789abcdef0",
        ),
        (
            "ec2:RunInstances",
            "arn:aws:ec2:us-east-1::image/ami-pinned",
        ),
        (
            "ec2:RunInstances",
            "arn:aws:ec2:us-east-1:000000000000:subnet/subnet-local",
        ),
        (
            "ec2:RunInstances",
            "arn:aws:ec2:us-east-1:000000000000:network-interface/eni-0123456789abcdef0",
        ),
        (
            "ec2:RunInstances",
            "arn:aws:ec2:us-east-1:000000000000:volume/vol-0123456789abcdef0",
        ),
        (
            "ec2:RunInstances",
            "arn:aws:ec2:us-east-1:000000000000:security-group/sg-local",
        ),
        (
            "ec2:CreateTags",
            "arn:aws:ec2:us-east-1:000000000000:instance/i-0123456789abcdef0",
        ),
    ];
    let mut db = crate::schema::test_db().unwrap();
    let mut snapshot = |allow: &[(&str, &str)]| {
        let statements: Vec<_> = allow
            .iter()
            .map(|(action, resource)| json!({"Effect":"Allow","Action":action,"Resource":resource}))
            .collect();
        let doc = json!({"Version":"2012-10-17","Statement":statements});
        let policy = Policy::parse(doc.to_string().as_bytes()).unwrap();
        let mut identities = Identities::new(&mut db);
        identities.set("operator", &policy).unwrap();
        identities.snapshot("operator").unwrap()
    };
    let allowed = snapshot(&required);
    permissions(&allowed, &record, &r, false).unwrap();
    for (i, (action, arn)) in required.iter().enumerate() {
        let mut subset = required.to_vec();
        subset.remove(i);
        let err = permissions(&snapshot(&subset), &record, &r, false).unwrap_err();
        assert_eq!(err.0, "AccessDenied");
        assert_eq!(
            err.1,
            format!("Identity policy does not allow {action} on {arn}.")
        );
    }
    record.resources.clear();
    assert!(permissions(&allowed, &record, &r, false).is_err());
    permissions(
        &snapshot(&[("ec2:TerminateInstances", required[1].1)]),
        &record,
        &r,
        true,
    )
    .unwrap();
}

#[test]
fn placement_requires_matching_declarations_native_rows_and_claims() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let mut record = stack();
    let mut r = instance();
    for (kind, id, vpc_id) in [
        (vpc::KIND, "vpc-local", ""),
        (SUBNET, "subnet-local", "vpc-local"),
        (vpc::security::KIND, "sg-local", "vpc-local"),
        (vpc::security::KIND, "sg-other", "vpc-other"),
    ] {
        let row: Network = serde_json::from_value(json!({"Kind":kind,"ID":id,"VPCID":vpc_id,
            "Region":record.region,"StackID":record.id,"Revision":1,"PublicIP":kind==SUBNET}))
        .unwrap();
        crate::ec2::store::write(&tx, &row, true).unwrap();
        record.resources.push(Resource {
            kind: kind.into(),
            physical_id: id.into(),
            logical_id: id.into(),
            properties: if vpc_id.is_empty() {
                json!({})
            } else {
                json!({"VpcId":vpc_id})
            },
            ..Default::default()
        });
    }
    records::insert(&tx, &record)?;
    for decl in &record.resources {
        tx.execute(
            "INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)",
            params![
                namespace(&record, decl),
                decl.kind,
                decl.physical_id,
                record.id
            ],
        )?;
    }
    placement(&tx, &record, &r)?;
    r.properties["NetworkInterfaces"] = json!([{"AssociatePublicIpAddress":"false"}]);
    assert!(
        placement(&tx, &record, &r)
            .unwrap_err()
            .1
            .contains("MapPublicIpOnLaunch")
    );
    r.properties["NetworkInterfaces"] = json!([{}]);
    for groups in [json!(["sg-other"]), json!(["sg-local", "sg-local"])] {
        r.properties["SecurityGroupIds"] = groups;
        assert_eq!(placement(&tx, &record, &r).unwrap_err().1, invalid().1);
    }
    r.properties["SecurityGroupIds"] = json!(["sg-local"]);
    record.resources.push(record.resources[0].clone());
    assert_eq!(placement(&tx, &record, &r).unwrap_err().1, invalid().1);
    record.resources.pop();
    placement(&tx, &record, &r)?;
    tx.execute(
        "DELETE FROM aws_cfn_ownership WHERE physical_id='subnet-local'",
        [],
    )?;
    assert_eq!(placement(&tx, &record, &r).unwrap_err().1, invalid().1);
    Ok(())
}
