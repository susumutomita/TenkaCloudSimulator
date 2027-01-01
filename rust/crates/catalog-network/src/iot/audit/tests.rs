use super::checks::{age, expiry};
use super::policies::broad;
use time::{Duration, macros::datetime};

#[test]
fn certificates_are_judged_at_the_exact_end_of_the_days() {
    let now = datetime!(2026-03-01 0:00 UTC);
    let (tick, code) = (Duration::MILLISECOND, |judged: Option<(_, String)>| {
        judged.map(|(code, _)| code)
    });
    let end = now + Duration::days(30);
    assert_eq!(
        code(expiry(now, 30, now - tick)),
        Some("CERTIFICATE_PAST_EXPIRATION")
    );
    for until in [now, end] {
        assert_eq!(
            code(expiry(now, 30, until)),
            Some("CERTIFICATE_APPROACHING_EXPIRATION")
        );
    }
    assert_eq!(code(expiry(now, 30, end + tick)), None);
    let old = now - Duration::days(365);
    assert_eq!(code(age(now, 365, old + tick)), None);
    let (code, reason) = age(now, 365, old).unwrap();
    assert_eq!(code, "CERTIFICATE_PAST_AGE_THRESHOLD");
    assert_eq!(
        reason,
        "The certificate has been ACTIVE since 2025-03-01T00:00:00Z, for 365 days or more."
    );
}

#[test]
fn a_wildcard_in_the_place_of_the_device_covers_the_fleet() {
    let gives = |statement: &str| {
        let document = format!(r#"{{"Statement":{statement}}}"#);
        broad("us-east-1", "000000000000", &document)
    };
    let connect = |resource: &str, more: &str| {
        gives(&format!(
            r#"{{"Effect":"Allow","Action":"iot:Connect","Resource":"{resource}"{more}}}"#
        ))
    };
    let prefix = "arn:aws:iot:us-east-1:000000000000:client/";
    for resource in [
        "*",
        "arn:aws:iot:*",
        "arn:*:iot:us-east-?:*:client/*",
        "arn:aws:iot:us-east-1:000000000000:client/?",
        "arn:aws:iot:us-east-1:000000000000:client/${iot:ClientId}",
    ] {
        assert_eq!(connect(resource, ""), ["iot:Connect"], "{resource}");
    }
    for resource in [
        format!("{prefix}one"),
        format!("{prefix}one-*"),
        "arn:aws:iot:eu-west-1:*:client/*".into(),
    ] {
        assert!(connect(&resource, "").is_empty(), "{resource}");
    }
    for value in ["true", r#""TRUE""#, r#"["true"]"#] {
        let condition =
            format!(r#","Condition":{{"Bool":{{"iot:connection.thing.isattached":{value}}}}}"#);
        let client = format!("{prefix}${{iot:ClientId}}");
        assert!(connect(&client, &condition).is_empty(), "{value}");
        assert_eq!(connect("*", &condition), ["iot:Connect"], "{value}");
    }
    // Only topic filters have + and #.
    assert_eq!(
        gives(
            r#"[{"Effect":"Allow","Action":["iot:Pub*","IOT:SUBSCRIBE"],"Resource":["arn:aws:iot:us-east-1:000000000000:topic/$aws/things/+/x","arn:aws:iot:us-east-1:000000000000:topicfilter/$aws/things/+/x"]}]"#
        ),
        ["iot:Subscribe"]
    );
    assert_eq!(gives(r#"[{"Effect":"Allow"}]"#).len(), 10);
    assert!(gives(r#"[{"Effect":"Deny"}, 1]"#).is_empty());
}
