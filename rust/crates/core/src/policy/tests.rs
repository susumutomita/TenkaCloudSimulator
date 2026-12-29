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
    let mut db = crate::schema::unbound_memory().unwrap();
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

#[test]
fn context_and_variable_names_use_simple_case_folding() {
    let allow = r#"{"Effect":"Allow","Action":"*","Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/Σ":"yes"}}}"#;
    let p = policy(allow);
    let mut values = PolicyContext::from([("aws:ResourceTag/ς".into(), "yes".into())]);
    assert_eq!(p.evaluate_known("get", "r", &values, &[]), Allowed);
    values.insert("aws:ResourceTag/σ".into(), "yes".into());
    assert_eq!(
        p.evaluate_with_context("get", "r", Some(&values)),
        ImplicitDeny
    );

    let deny = allow.replace("Allow", "Deny");
    let p = policy(&format!("[{ALL},{deny}]"));
    assert_eq!(
        p.evaluate_known("get", "r", &PolicyContext::new(), &["aws:ResourceTag/ς"]),
        Allowed
    );

    let p = policy(r#"{"Effect":"Allow","Action":"*","Resource":"user/${awſ:userid}"}"#);
    let ctx = PolicyContext::from([("aws:userid".into(), "reader".into())]);
    assert_eq!(
        p.evaluate_with_context("get", "user/reader", Some(&ctx)),
        Allowed
    );
}

#[test]
fn action_case_mapping_is_lowercase_per_rune() {
    let p = policy(r#"{"Effect":"Allow","Action":"AΣ","Resource":"*"}"#);
    assert_eq!(p.evaluate("aσ", "r"), Allowed);
    assert_eq!(p.evaluate("aς", "r"), ImplicitDeny);
}

#[test]
fn decoding_precedes_policy_checks() {
    let reject = |doc: &str| Policy::parse(doc.as_bytes()).unwrap_err().to_string();
    for (doc, reason) in [
        (
            r#"{"Statement":[{"Z":1,"A":0}]}"#,
            r#"json: unknown field "Z""#,
        ),
        (
            r#"{"Statement":{"Condition":{}}}"#,
            "empty Condition is unsupported",
        ),
        (
            r#"{"Statement":{"Condition":{"StringLike":{"aws:userid":null}}}}"#,
            "null condition value",
        ),
        (
            r#"{"Statement":{"Effect":true}}"#,
            "json: cannot unmarshal bool into Go struct field .Statement.Effect of type string",
        ),
        (
            r#"{"Statement":[false]}"#,
            "json: cannot unmarshal bool into Go struct field .Statement of type core.Statement",
        ),
        (
            r#"{"Statement":{"Bad":0,"Action":[true]}}"#,
            "json: cannot unmarshal bool into Go struct field .Statement.Action of type string",
        ),
        (
            r#"{"Version":1e400}"#,
            "json: cannot unmarshal number into Go struct field .Version of type string",
        ),
        (
            r#"{"Statement":{"Resource":1}}"#,
            "json: cannot unmarshal number into Go struct field .Statement.Resource of type []string",
        ),
        (
            r#"{"Statement":[{"Sid":{} }]}"#,
            "json: cannot unmarshal object into Go struct field .Statement.Sid of type string",
        ),
        (
            r#"{"Version":"2012-10-17","Statement":[null,{"Unknown":1}]}"#,
            r#"json: unknown field "Unknown""#,
        ),
        (
            r#"{"x":1,}"#,
            "invalid character '}' looking for beginning of object key string",
        ),
        (
            r#"{"x":"\u00xy"}"#,
            r"invalid character 'x' in \u hexadecimal character escape",
        ),
        ("nul", "unexpected EOF"),
        ("[true", "EOF"),
    ] {
        assert_eq!(
            reject(doc),
            format!("unsupported or invalid policy: {reason}"),
            "{doc}"
        );
    }
    assert_eq!(
        reject(r#"{"Version":"2012-10-17","Statement":[null]}"#),
        "Effect must be Allow or Deny"
    );
}

#[test]
fn json_replaces_invalid_unicode_without_touching_literal_escapes() {
    let doc = policy(
        r#"{"Sid":"\ud800|\udfff|\ud83d\ude00|\\ud800","Effect":"Allow","Action":"*","Resource":"*"}"#,
    );
    assert!(
        doc.document()
            .unwrap()
            .contains("\u{fffd}|\u{fffd}|😀|\\\\ud800")
    );
    let mut bytes = br#"{"Version":"2012-10-17","Statement":{"Sid":""#.to_vec();
    bytes.extend_from_slice(&[0xe2, 0x82]);
    bytes.extend_from_slice(br#"","Effect":"Allow","Action":"*","Resource":"*"}}"#);
    assert!(
        Policy::parse(&bytes)
            .unwrap()
            .document()
            .unwrap()
            .contains("\u{fffd}\u{fffd}")
    );
}

#[test]
fn null_keeps_previous_string_when_unicode_aliases_match() {
    // U+017F folds with S but stays distinct under strings.ToLower.
    let p = Policy::parse(
        r#"{"Version":"2012-10-17","Verſion":null,"Statement":{"Sid":"first","ſid":null,"Effect":"Allow","Action":"*","Resource":"*"}}"#.as_bytes()
    ).unwrap();
    let mut db = rusqlite::Connection::open_in_memory().unwrap();
    db.execute_batch(
        "CREATE TABLE identity_policies(name TEXT PRIMARY KEY,document TEXT NOT NULL);",
    )
    .unwrap();
    Identities::new(&mut db).create("test", &p).unwrap();
    let stored: String = db
        .query_row(
            "SELECT document FROM identity_policies WHERE name='test'",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(
        stored,
        r#"{"Version":"2012-10-17","Statement":[{"Sid":"first","Effect":"Allow","Action":["*"],"Resource":["*"]}]}"#
    );
    let replaced =
        policy(r#"{"Sid":"first","ſid":"second","Effect":"Allow","Action":"*","Resource":"*"}"#);
    assert!(replaced.document().unwrap().contains(r#""Sid":"second""#));
    let null_list = br#"{"Version":"2012-10-17","Statement":{"Sid":null,"Effect":"Allow","Action":null,"Resource":"*"}}"#;
    assert_eq!(
        Policy::parse(null_list).unwrap_err().to_string(),
        "policy patterns must be 1–1024 bytes"
    );
}

#[test]
fn malformed_multiline_keys_and_quoted_unknown_names() {
    for (doc, reason) in [
        (
            "{\"x\":1,\nbad}",
            "invalid character 'b' looking for beginning of object key string",
        ),
        (
            "{\"x\":1,\r\n    bad}",
            "invalid character 'b' looking for beginning of object key string",
        ),
        ("{\nbad}", "invalid character 'b'"),
        (
            r#"{"a\u0000\u0001\u0007\b\t\n\u000b\f\r\u001f\u007f\u0080\u00a0\u2028\u200b\u0301😀\"\\":1}"#,
            r#"json: unknown field "a\x00\x01\a\b\t\n\v\f\r\x1f\x7f\u0080\u00a0\u2028\u200b́😀\"\\""#,
        ),
    ] {
        assert_eq!(
            Policy::parse(doc.as_bytes()).unwrap_err().to_string(),
            format!("unsupported or invalid policy: {reason}")
        );
    }
}
