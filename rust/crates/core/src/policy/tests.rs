use super::{ADMINISTRATOR, Decision::*, Error, Identities, Policy, PolicyContext};

fn policy(statement: &str) -> Policy {
    Policy::parse(format!(r#"{{"Version":"2012-10-17","Statement":{statement}}}"#).as_bytes())
        .unwrap()
}
const ALL: &str = r#"{"Effect":"Allow","Action":"*","Resource":"*"}"#;

#[test]
fn strict_decoding_and_go_persistence_format() {
    let prefix =
        r#"{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"*","Resource":"*","#;
    for extra in [
        r#""aCtion":"get""#,
        r#""NotAction":"get""#,
        r#""Condition":{}"#,
        r#""Condition":{"StringEquals":{"aws:userid":"alice","AWS:UserId":"bob"}}"#,
        r#""Condition":{"StringLike":{"aws:userid":"${aws:username}"}}"#,
        r#""Condition":{"ArnLike":{"iam:PolicyARN":"arn:aws:*"}}"#,
        r#""Condition":{"StringEquals":{"aws:userid":null}}"#,
    ] {
        assert!(
            Policy::parse(format!("{prefix}{extra}}}}}").as_bytes()).is_err(),
            "{extra}"
        );
    }
    let p = policy(
        r#"{"effect":"Allow","action":"get","resource":"<a>&","Condition":{"StringEquals":{"aws:userid":"reader"}}}"#,
    );
    assert_eq!(
        p.document().unwrap(),
        r#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["get"],"Resource":["\u003ca\u003e\u0026"],"Condition":{"StringEquals":{"aws:userid":["reader"]}}}]}"#
    );
}

#[test]
fn condition_unknown_absent_and_denied_have_distinct_effects() {
    let deny = r#"{"Effect":"Deny","Action":"s3:Get*","Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/locked":"yes"}}}"#;
    let p = policy(&format!("[{ALL},{deny}]"));
    let empty = PolicyContext::new();
    assert_eq!(p.evaluate("S3:getObject", "r"), ExplicitDeny);
    assert_eq!(
        p.evaluate_with_context("s3:GetObject", "r", Some(&empty)),
        Allowed
    );
    assert_eq!(
        p.evaluate_known("s3:GetObject", "r", &empty, &["AWS:resourceTag/"]),
        Allowed
    );
    let mut values = PolicyContext::from([("AWS:ResourceTag/locked".into(), "yes".into())]);
    assert_eq!(
        p.evaluate_known("s3:GetObject", "r", &values, &[]),
        ExplicitDeny
    );
    values.insert("aws:ResourceTag/locked".into(), "no".into());
    assert_eq!(
        p.evaluate_known("s3:GetObject", "r", &values, &[]),
        ExplicitDeny
    );
    assert_eq!(p.evaluate("s3:List", "r"), Allowed);
}

#[test]
fn resource_variables_are_literal_and_arn_wildcards_stop_at_colons() {
    let p = policy(
        r#"{"Effect":"Allow","Action":"iam:*","Resource":"session/${aws:userid}-?","Condition":{"ArnEquals":{"iam:PolicyARN":"arn:aws:iam::*:policy/team*"}}}"#,
    );
    let mut ctx = PolicyContext::from([
        ("aws:userid".into(), "role:*".into()),
        (
            "iam:PolicyARN".into(),
            "arn:aws:iam::aws:policy/team-a".into(),
        ),
    ]);
    assert_eq!(
        p.evaluate_known("iam:Attach", "session/role:*-猫", &ctx, &[]),
        Allowed
    );
    assert_eq!(
        p.evaluate_known("iam:Attach", "session/role:bob-a", &ctx, &[]),
        ImplicitDeny
    );
    ctx.insert(
        "iam:PolicyARN".into(),
        "arn:aws:iam::aws:other:policy/team-a".into(),
    );
    assert_eq!(
        p.evaluate_known("iam:Attach", "session/role:*-a", &ctx, &[]),
        ImplicitDeny
    );
}

#[test]
fn permissions_boundary_limits_grants_and_survives_action_projection() {
    let raw=br#"{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"*","Resource":"*"},"Boundary":[{"Effect":"Allow","Action":"sqs:*","Resource":"*"},{"Effect":"Deny","Action":"sqs:Delete*","Resource":"*"}]}"#;
    assert!(Policy::parse(raw).is_err());
    let role = Policy::parse_role(raw).unwrap();
    for (a, decision) in [
        ("sqs:Read", Allowed),
        ("sqs:DeleteQueue", ExplicitDeny),
        ("s3:Get", BoundaryDeny),
    ] {
        assert_eq!(role.evaluate(a, "*"), decision);
        assert_eq!(role.about(a).evaluate(a, "*"), decision);
    }
}

#[test]
fn snapshots_limits_and_storage_failures_are_independent() {
    let mut db = crate::schema::unbound_memory(&Default::default()).unwrap();
    let mut ids = Identities::new(&mut db);
    let allow = policy(ALL);
    assert!(ids.set(ADMINISTRATOR, &allow).is_err());
    ids.create("reader", &allow).unwrap();
    assert!(matches!(
        ids.create("reader", &allow),
        Err(Error::PreconditionFailed)
    ));
    let first = ids.snapshot("reader").unwrap();
    let deny = policy(r#"{"Effect":"Deny","Action":"*","Resource":"*"}"#);
    ids.set("reader", &deny).unwrap();
    assert_eq!(first.decision("a", "r"), Allowed);
    assert_eq!(ids.decision("reader", "a", "r").unwrap(), ExplicitDeny);
    assert_eq!(ids.names().unwrap(), [ADMINISTRATOR, "reader"]);
    db.execute_batch("WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<999) INSERT INTO identity_policies SELECT n, document FROM seq,identity_policies WHERE name='reader'").unwrap();
    let mut ids = Identities::new(&mut db);
    assert!(matches!(
        ids.create("another", &allow),
        Err(Error::ServiceUnavailable)
    ));
    ids.set("reader", &allow).unwrap();
    ids.delete("reader").unwrap();
    assert_eq!(ids.decision("reader", "a", "r").unwrap(), ImplicitDeny);
    db.execute_batch("DROP TABLE identity_policies").unwrap();
    assert!(Identities::new(&mut db).snapshot("reader").is_err());
}
