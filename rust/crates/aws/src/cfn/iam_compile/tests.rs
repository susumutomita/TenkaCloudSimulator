use super::*;

fn document() -> Value {
    json!({"Version":"2012-10-17","Statement":{"Effect":"Allow","Resource":"*","Action":"s3:ListBucket"}})
}

fn role() -> Resource {
    Resource {
        logical_id: "Role".into(),
        physical_id: "Web".into(),
        kind: ROLE.into(),
        properties: json!({
            "RoleName":"Web",
            "Policies":[{"PolicyName":"read","PolicyDocument":document()}],
            "AssumeRolePolicyDocument":{"Version":"2012-10-17","Statement":{
                "Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"ec2.amazonaws.com"}
            }}
        }),
        ..Default::default()
    }
}

#[test]
fn inline_legacy_and_pinned_native() {
    for (arn, native) in [
        (
            "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole",
            false,
        ),
        ("arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore", true),
    ] {
        let mut r = role();
        r.properties["ManagedPolicyArns"] = json!([arn]);
        let mut record = Record {
            resources: vec![r.clone()],
            ..Default::default()
        };
        roles(&mut record, vec![r], NAMED).unwrap();
        let saved = &record.resources[0];
        if native {
            assert_eq!(saved.native_iam, Some(json!({"Generation":""})));
            assert!(saved.properties.get("SimulatorPolicy").is_none());
        } else {
            assert!(saved.native_iam.is_none());
            assert_eq!(
                saved.properties["SimulatorPolicy"],
                r#"{"Statement":{"Action":"s3:ListBucket","Effect":"Allow","Resource":"*"},"Version":"2012-10-17"}"#
            );
        }
    }
}

#[test]
fn profiles_use_exact_active_names_only() {
    let r = role();
    let mut record = Record {
        resources: vec![r.clone()],
        ..Default::default()
    };
    let (_, marker) = resource(&record, "P", PROFILE, NAMED, &json!({"Roles":["web"]})).unwrap();
    record.resources.push(Resource {
        kind: PROFILE.into(),
        native_iam: marker,
        ..Default::default()
    });
    assert_eq!(
        roles(&mut record, vec![r.clone()], NAMED).unwrap_err().1,
        "Instance profiles require exact in-template role names"
    );
    record.resources[1].native_iam.as_mut().unwrap()["RoleName"] = json!("Web");
    roles(&mut record, vec![r.clone()], NAMED).unwrap();
    assert!(record.resources[0].native_iam.is_some());
    record.resources.remove(0);
    assert_eq!(
        roles(&mut record, vec![r], "CAPABILITY_IAM").unwrap_err().1,
        "Explicit RoleName requires CAPABILITY_NAMED_IAM."
    );
}

#[test]
fn generated_name_and_managed_arn() {
    let record = Record {
        name: "Demo".into(),
        id: "s1".into(),
        ..Default::default()
    };
    let (name, marker) = resource(&record, "Role", ROLE, "CAPABILITY_IAM", &json!({})).unwrap();
    assert_eq!(name, "Demo-Role-4797df200678ab95");
    assert!(marker.is_none());
    let props = json!({"ManagedPolicyName":"read","PolicyDocument":document()});
    assert_eq!(
        resource(&record, "P", POLICY, "CAPABILITY_IAM", &props)
            .unwrap_err()
            .1,
        "Explicit IAM names require CAPABILITY_NAMED_IAM."
    );
    let (arn, marker) = resource(&record, "P", POLICY, NAMED, &props).unwrap();
    assert_eq!(arn, "arn:aws:iam::000000000000:policy/read");
    assert_eq!(marker, Some(json!({"Generation":""})));
    assert_eq!(
        resource(&record, "P", POLICY, NAMED, &json!({"PolicyDocument":{}}))
            .unwrap_err()
            .1,
        "Use the supported identity-policy grammar."
    );
}

#[test]
fn native_rejects_aws_trust_and_bad_duration() {
    let mut r = role();
    r.properties["Policies"] = json!([]);
    r.properties["MaxSessionDuration"] = json!("43201");
    assert_eq!(
        roles(&mut Record::default(), vec![r.clone()], NAMED)
            .unwrap_err()
            .1,
        "MaxSessionDuration must be 3600–43200."
    );
    r.properties["AssumeRolePolicyDocument"]["Statement"]["Principal"] =
        json!({"AWS":"arn:aws:iam::000000000000:root"});
    assert_eq!(
        roles(&mut Record::default(), vec![r], NAMED).unwrap_err().1,
        "Native CFN roles support Service trust without AWS principals or Conditions."
    );
}
