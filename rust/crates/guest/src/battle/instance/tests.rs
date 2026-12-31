use super::*;
use serde_json::json;

fn properties() -> Value {
    json!({"ImageId":"ami-1","InstanceType":"t3.micro","IamInstanceProfile":"profile","SubnetId":"subnet","SecurityGroupIds":["sg-1"],"UserData":"YQ=="})
}
#[test]
fn validation_order_and_scope() {
    let p = properties();
    let images = Images::new(vec!["ami-1".into()]);
    let other = Images::new(vec!["ami-1".into()]);
    assert_eq!(
        images.public_parameter("/aws/service/ami-amazon-linux-latest/"),
        None
    );
    assert_eq!(
        images.public_parameter("/aws/service/ami-amazon-linux-latest/example"),
        Some("ami-1")
    );
    let compiled = compile("stack", "Server", p).unwrap();
    let plan = images.prepare("ap-northeast-1", &compiled).unwrap();
    assert!(plan.belongs_to(&images));
    assert!(!plan.belongs_to(&other));
    assert_eq!(plan.data().user_data, b"a");
    assert_eq!(plan.data().metadata_hops, 2);
    assert_eq!(
        compiled.public_dns(),
        format!("{}.simulator.invalid", plan.data().instance_id)
    );
    let mut calls = Vec::new();
    compiled
        .authorize("ap-northeast-1", false, &[("profile", "role")], |a, r| {
            calls.push((a.to_owned(), r.to_owned()));
            Ok(())
        })
        .unwrap();
    assert_eq!(calls.len(), 7);
    assert_eq!(calls[0].0, "iam:PassRole");
    assert_eq!(
        calls[6].1,
        "arn:aws:ec2:ap-northeast-1:000000000000:security-group/sg-1"
    );
    assert!(
        compiled
            .authorize("r", false, &[], |_, _| unreachable!())
            .is_err()
    );
    compiled
        .authorize("r", true, &[], |a, _| {
            assert_eq!(a, "ec2:TerminateInstances");
            Ok(())
        })
        .unwrap();
}
#[test]
fn bounded_user_data_and_configuration() {
    for (n, ok) in [(16384, true), (16385, false)] {
        let mut p = properties();
        p["UserData"] = STANDARD.encode(vec![0; n]).into();
        assert_eq!(compile("stack", "Server", p).is_ok(), ok)
    }
    for (key, v) in [
        ("UserData", json!("YR==")),
        ("MetadataOptions", json!({"HttpTokens":"optional"})),
        ("MetadataOptions", json!({"HttpPutResponseHopLimit":65})),
        ("SecurityGroupIds", json!(["g", "g"])),
        ("Tags", json!([{"Key":"AWS:key","Value":"x"}])),
    ] {
        let mut p = properties();
        p[key] = v;
        assert!(compile("stack", "Server", p).is_err(), "{key}");
    }
}

// The template adapter retains the original spelling of numeric YAML
// scalars as strings. These are resolved properties, not AWS wire inputs.
fn cases() -> Vec<Value> {
    let p = properties();
    let mut cases = vec![p.clone()];
    for k in [
        "ImageId",
        "InstanceType",
        "IamInstanceProfile",
        "SubnetId",
        "SecurityGroupIds",
        "UserData",
    ] {
        let mut missing = p.clone();
        missing.as_object_mut().unwrap().remove(k);
        cases.push(missing);
        for value in [
            json!(null),
            json!(false),
            json!(""),
            json!("42"),
            json!([]),
            json!({}),
        ] {
            let mut v = p.clone();
            v[k] = value;
            cases.push(v)
        }
    }
    let mut add = |key: &str, values: Value| {
        for item in values.as_array().unwrap() {
            let mut v = p.clone();
            v[key] = item.clone();
            cases.push(v)
        }
    };
    add("InstanceType", json!(["t3.small", "t3.medium", "bad"]));
    add("ImageId", json!(["ami-2"]));
    add("Other", json!(["a"]));
    add(
        "SecurityGroupIds",
        json!([
            ["a", "b"],
            ["a", "a"],
            [""],
            ["a", "b", "c", "d", "e", "f"],
            ["1"]
        ]),
    );
    add(
        "UserData",
        json!([
            "YR==",
            "YQ",
            "YQ==\r\n",
            "\n",
            STANDARD.encode(vec![b'x'; 16384]),
            STANDARD.encode(vec![b'x'; 16385])
        ]),
    );
    add(
        "Tags",
        json!([null,[],[{"Key":"k","Value":"v"}],[{"Key":"AWS:k","Value":"v"}]]),
    );
    add(
        "MetadataOptions",
        json!([null,{},{"HttpTokens":"required"},{"HttpTokens":"optional"}]),
    );
    for limit in json!([
        "0", "1", "2", "3.0", "1.5", "64", "65", null, "+1", "01", "2", "64"
    ])
    .as_array()
    .unwrap()
    {
        add(
            "MetadataOptions",
            json!([{"HttpPutResponseHopLimit":limit}]),
        )
    }
    for index in json!(["0", "1", "0", true, null]).as_array().unwrap() {
        let mut v = p.clone();
        let map = v.as_object_mut().unwrap();
        let subnet = map.remove("SubnetId").unwrap();
        let groups = map.remove("SecurityGroupIds").unwrap();
        v["NetworkInterfaces"] = json!([{"DeviceIndex":index,"SubnetId":subnet,"GroupSet":groups,"AssociatePublicIpAddress":true}]);
        cases.push(v)
    }
    cases
}
#[test]
fn go_template_plan_records() {
    let images = Images::new(vec!["ami-1".into()]);
    let mut digest = Sha256::new();
    let cases = cases();
    assert_eq!(cases.len(), 84);
    for p in cases {
        let answer = compile("stack", "Server", p)
            .and_then(|c| images.prepare("ap-northeast-1", &c))
            .map(|p| p.canonical)
            .unwrap_or_else(|e| e.to_string());
        digest.update(answer);
        digest.update(b"\n");
    }
    assert_eq!(
        format!("{:x}", digest.finalize()),
        "24320a4edd346771d7b4fe085ec7f59ad639f571472c15a94312be56716d17f4"
    );
}
