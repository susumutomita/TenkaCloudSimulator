use super::*;

fn fields(json: &str) -> Fields {
    crate::raw::json_object(json.as_bytes()).unwrap()
}

#[test]
fn only_local_names_are_listed_and_an_arn_stays_in_its_region() {
    use foundation::{Error, Reply, inventory, target};
    let models = [
        "global.example",
        "local.a",
        "local.bad:",
        "local.a2:2:3:4",
        "local.Case",
        "local.fixture",
    ]
    .map(String::from);
    let arn = "arn:aws:bedrock:us-east-1::foundation-model/local.fixture";
    let Ok(Reply::Summaries(rows)) = inventory("us-east-1", None, &models) else {
        panic!()
    };
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0].arn, arn);
    for id in ["local.fixture", arn] {
        assert_eq!(target("us-east-1", Some(id)).unwrap(), arn);
        assert!(matches!(
            inventory("us-east-1", Some(id), &models),
            Ok(Reply::Details(row)) if row.id == "local.fixture"
        ));
    }
    assert_eq!(target("us-west-2", Some(arn)), Err(Error::InvalidArn));
    assert_eq!(
        inventory("us-east-1", Some("global.example"), &models),
        Err(Error::NotFound)
    );
}

#[test]
fn a_guardrail_takes_the_names_of_its_reply() {
    let mut input = fields(
        r#"{"name":"a","topicPolicyConfig":{"topicsConfig":[{"name":"x"}]},
            "kmsKeyId":"arn:aws:kms:us-east-1:000000000000:key/00000000-0000-4000-8000-000000000000"}"#,
    );
    policies(&mut input).unwrap();
    assert_eq!(
        input.keys().collect::<Vec<_>>(),
        ["kmsKeyArn", "name", "topicPolicy"]
    );
    let Raw::Object(policy) = &input["topicPolicy"] else {
        panic!()
    };
    assert!(policy.contains_key("topics"));
    for refused in [r#"{"kmsKeyId":"alias/a"}"#, r#"{"crossRegionConfig":{}}"#] {
        assert!(policies(&mut fields(refused)).is_err());
    }
    for (arn, known) in [
        (
            "arn:aws:bedrock:us-east-1::foundation-model/a.b-c:1:0",
            true,
        ),
        ("arn:aws:bedrock:us-east-1::foundation-model/a", false),
        (
            "arn:aws:bedrock:us-east-1:000000000000:inference-profile/us.a.b",
            false,
        ),
    ] {
        assert_eq!(foundation_arn(arn), known, "{arn}");
    }
}
