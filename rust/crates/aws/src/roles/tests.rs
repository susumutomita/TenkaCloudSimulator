use super::*;
use std::time::Duration;
use tenka_sim_core::{Task, policy::ADMINISTRATOR};

struct Fixture(u8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1234
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        buf.fill(self.0);
        Ok(())
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
    fn log(&self, _: &str) {}
}
const TRUST: &str = r#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::999999999999:root"},"Action":"sts:AssumeRole"}]}"#;
const POLICY: &str = r#"{"Version":"2012-10-17", "Statement":{"Resource":"*","Action":"ssm:GetParameter","Effect":"Allow"}}"#;
fn call(
    db: &mut Connection,
    action: &str,
    name: &str,
    params: &[(&str, &str)],
) -> Result<Option<String>> {
    let mut values: Params = params
        .iter()
        .map(|(k, v)| (k.to_string(), v.to_string()))
        .collect();
    if !name.is_empty() {
        values.insert("RoleName".into(), name.into());
    }
    query(db, &Fixture(0xab), ADMINISTRATOR, action, &values).1
}

fn create(db: &mut Connection, name: &str) -> String {
    call(
        db,
        "CreateRole",
        name,
        &[
            ("AssumeRolePolicyDocument", TRUST),
            ("Description", "<Test>\t&"),
        ],
    )
    .unwrap()
    .unwrap()
}

fn put(db: &mut Connection, name: &str, doc: &str) -> Result<Option<String>> {
    call(
        db,
        "PutRolePolicy",
        "viewer",
        &[("PolicyName", name), ("PolicyDocument", doc)],
    )
}

fn aggregate(db: &Connection) -> Option<String> {
    db.query_row(
        "SELECT document FROM identity_policies WHERE name='Viewer'",
        [],
        |r| r.get(0),
    )
    .optional()
    .unwrap()
}

#[test]
fn lifecycle_preserves_wire_documents_and_retired_claim() {
    let mut db = crate::schema::test_db().unwrap();
    let xml = create(&mut db, "Viewer");
    assert!(xml.contains("<RoleId>AROAABABABABABABABAB</RoleId>"));
    assert!(xml.contains("<CreateDate>1970-01-01T00:00:01.234Z</CreateDate>"));
    assert!(xml.contains("<Description>&lt;Test&gt;&#x9;&amp;</Description>"));
    assert_eq!(call(&mut db, "GetRole", "viewer", &[]).unwrap(), Some(xml));
    let role = get(&db, "viewer").unwrap();
    assert_eq!(role.trust, TRUST);
    assert!(
        role.trust_allows(
            "999999999999",
            "user",
            "arn:aws:iam::999999999999:user/user",
            ""
        )
        .unwrap()
    );
    assert!(
        !role
            .trust_allows(
                "000000000000",
                "user",
                "arn:aws:iam::000000000000:user/user",
                ""
            )
            .unwrap()
    );
    assert_eq!(aggregate(&db), None);
    assert_eq!(put(&mut db, "Read", POLICY).unwrap(), None);
    assert_eq!(
        aggregate(&db).unwrap(),
        r#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["ssm:GetParameter"],"Resource":["*"]}]}"#
    );
    let saved = call(
        &mut db,
        "GetRolePolicy",
        "viewer",
        &[("PolicyName", "Read")],
    )
    .unwrap()
    .unwrap();
    assert!(saved.starts_with("<RoleName>Viewer</RoleName><PolicyName>Read</PolicyName><PolicyDocument>%7B%22Version%22%3A%222012-10-17%22%2C%20"));
    assert_eq!(
        call(&mut db, "DeleteRole", "viewer", &[]).unwrap_err().code,
        "DeleteConflict"
    );
    call(
        &mut db,
        "DeleteRolePolicy",
        "Viewer",
        &[("PolicyName", "Read")],
    )
    .unwrap();
    assert_eq!(aggregate(&db), None);
    call(&mut db, "DeleteRole", "Viewer", &[]).unwrap();
    assert_eq!(get(&db, "Viewer").unwrap_err().code, "NoSuchEntity");
    assert!(crate::identity::mutate(&mut db, "viewer", None, false).is_err());
    let params = Params::from([
        ("RoleName".into(), "viewer".into()),
        ("AssumeRolePolicyDocument".into(), TRUST.into()),
    ]);
    query(&mut db, &Fixture(1), ADMINISTRATOR, "CreateRole", &params)
        .1
        .unwrap();
    let replaced = get(&db, "Viewer").unwrap();
    assert_ne!(role.id, replaced.id);
    assert_eq!(replaced.name, "viewer");
}
#[test]
fn denial_before_lookup_and_strict_trust() {
    let mut db = crate::schema::test_db().unwrap();
    let params = Params::from([("RoleName".into(), "missing".into())]);
    let (decision, result) = query(&mut db, &Fixture(0), "unknown", "GetRole", &params);
    assert_eq!(decision, Some("implicitDeny"));
    assert_eq!(result.unwrap_err().code, "AccessDenied");
    for bad in [
        TRUST.replace("Principal", "principal"),
        TRUST.replace(r#""AWS":"#, r#""A\u0057S":"123456789012","AWS":"#),
        TRUST.replace("arn:aws:iam::999999999999:root", "*"),
        TRUST.replace("sts:AssumeRole", "sts:*"),
        TRUST.replace("Allow", "allow"),
        format!("{TRUST}{{}}"),
    ] {
        assert_eq!(
            call(
                &mut db,
                "CreateRole",
                "Viewer",
                &[("AssumeRolePolicyDocument", &bad)]
            )
            .unwrap_err()
            .code,
            "MalformedPolicyDocument"
        );
    }
    let conditioned = TRUST.replace(
        r#""Effect":"Allow""#,
        r#""Effect":"Allow","Condition":{"StringEquals":{"sts:ExternalId":["ab","cd"]}}"#,
    );
    let trust = document::trust(&conditioned).unwrap();
    assert!(!trust.allows("999999999999", "user", "caller", ""));
    assert!(trust.allows("999999999999", "user", "caller", "ab"));
    let denied = TRUST.replace(
        "}]}",
        r#"},{"Effect":"Deny","Principal":{"AWS":"999999999999"},"Action":"sts:AssumeRole"}]}"#,
    );
    assert!(
        !document::trust(&denied)
            .unwrap()
            .allows("999999999999", "user", "caller", "")
    );
}
#[test]
fn pagination_and_rollback() {
    let mut db = crate::schema::test_db().unwrap();
    create(&mut db, "Viewer");
    create(&mut db, "ABC");
    let page = call(&mut db, "ListRoles", "", &[("MaxItems", "1")])
        .unwrap()
        .unwrap();
    assert!(page.ends_with("</Roles><IsTruncated>true</IsTruncated><Marker>QUJD</Marker>"));
    let page = call(&mut db, "ListRoles", "", &[("Marker", "QUJD")])
        .unwrap()
        .unwrap();
    assert!(page.starts_with("<Roles><member><RoleName>Viewer</RoleName>"));
    for i in 0..10 {
        put(&mut db, &format!("P{i}"), POLICY).unwrap();
    }
    let old = aggregate(&db);
    assert_eq!(
        put(&mut db, "Extra", POLICY).unwrap_err().code,
        "LimitExceeded"
    );
    assert_eq!(aggregate(&db), old);
    assert_eq!(
        call(&mut db, "ListRolePolicies", "viewer", &[("MaxItems", "1")])
            .unwrap()
            .unwrap(),
        "<PolicyNames><member>P0</member></PolicyNames><IsTruncated>true</IsTruncated><Marker>UDA</Marker>"
    );
    db.execute_batch("CREATE TRIGGER alter_sibling AFTER UPDATE ON aws_iam_role_policies BEGIN DELETE FROM aws_iam_role_policies WHERE name='P9'; END;").unwrap();
    assert_eq!(
        put(&mut db, "P0", POLICY).unwrap_err().code,
        "ServiceFailure"
    );
    assert_eq!(aggregate(&db), old);
    assert!(call(&mut db, "GetRolePolicy", "viewer", &[("PolicyName", "P9")]).is_ok());
}
#[test]
fn permissions_boundary_and_missing_policy_are_atomic() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    crate::iam::bind(&tx, &Fixture(1)).unwrap();
    tx.commit().unwrap();
    let mut bounded = |boundary: &str| {
        call(
            &mut db,
            "CreateRole",
            "Viewer",
            &[
                ("PermissionsBoundary", boundary),
                ("AssumeRolePolicyDocument", TRUST),
            ],
        )
    };
    assert_eq!(
        bounded("arn:aws:iam::000000000000:policy/Missing")
            .unwrap_err()
            .code,
        "NoSuchEntity"
    );
    let xml = bounded("arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole")
        .unwrap()
        .unwrap();
    assert!(xml.contains("<PermissionsBoundaryType>Policy</PermissionsBoundaryType>"));
    assert!(
        aggregate(&db)
            .unwrap()
            .contains(r#""Statement":[],"Boundary":["#)
    );
    put(&mut db, "Read", POLICY).unwrap();
    assert_eq!(
        Identities::new(&mut db)
            .decision("Viewer", "ssm:GetParameter", "*")
            .unwrap(),
        Decision::BoundaryDeny
    );
    call(&mut db, "DeleteRolePermissionsBoundary", "Viewer", &[]).unwrap();
    assert_eq!(
        Identities::new(&mut db)
            .decision("Viewer", "ssm:GetParameter", "*")
            .unwrap(),
        Decision::Allowed
    );
}
