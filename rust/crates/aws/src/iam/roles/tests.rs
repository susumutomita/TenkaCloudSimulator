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
    let mut values: BTreeMap<_, _> = params
        .iter()
        .map(|(k, v)| (k.to_string(), v.to_string()))
        .collect();
    if !name.is_empty() {
        values.insert("RoleName".into(), name.into());
    }
    query(db, &Fixture(0xab), ADMINISTRATOR, action, &values.into()).1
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
    let params = Params::from(BTreeMap::from([
        ("RoleName".into(), "viewer".into()),
        ("AssumeRolePolicyDocument".into(), TRUST.into()),
    ]));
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
    let params = Params::from(BTreeMap::from([("RoleName".into(), "missing".into())]));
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

#[test]
fn create_role_checks_bytes_after_authorization_and_keeps_trust_escapes() {
    let mut db = crate::schema::test_db().unwrap();
    let trust = TRUST.replace(r#""Effect":"Allow""#, r#""Effect":"Allow","Sid":"\uD800""#);
    let body = form_urlencoded::Serializer::new(String::new())
        .append_pair("Version", "2010-05-08")
        .append_pair("Action", "CreateRole")
        .append_pair("RoleName", "Viewer")
        .append_pair("AssumeRolePolicyDocument", &trust)
        .finish();
    let mut send = |principal: &str, description: &str| {
        let request = ::http::Request::post("/")
            .header("x-simulator-service", "iam")
            .body(format!("{body}&Descr%69ption={description}").into_bytes())
            .unwrap();
        let reply = http::handle(
            &mut db,
            &Fixture(0xab),
            principal,
            &request,
            &Default::default(),
        )
        .unwrap();
        (
            reply.status().as_u16(),
            reply.headers()["x-simulator-iam-decision"]
                .to_str()
                .unwrap()
                .to_owned(),
            String::from_utf8(reply.into_body()).unwrap(),
        )
    };
    assert_eq!(send("unknown", "%FF").0, 403);
    assert_eq!(send(ADMINISTRATOR, "%FF&Path=%2Ftest").0, 501);
    let (status, decision, xml) = send(ADMINISTRATOR, "%FF");
    assert_eq!(status, 400);
    assert_eq!(decision, "allowed");
    assert!(xml.contains("Description must use at most1000 permitted IAM characters."));
    let (status, _, xml) = send(ADMINISTRATOR, "%EF%BF%BD");
    assert_eq!(status, 400);
    assert!(xml.contains("Description contains characters outside the documented IAM range."));
    let (status, _, xml) = send(ADMINISTRATOR, "ok");
    assert_eq!(status, 200);
    assert!(xml.contains("%5CuD800"));
    assert_eq!(get(&db, "Viewer").unwrap().trust, trust);
}

#[test]
fn profile_membership_is_atomic_and_generation_bound() {
    let mut db = crate::schema::test_db().unwrap();
    create(&mut db, "Viewer");
    let name = [("InstanceProfileName", "Team")];
    let created = call(&mut db, "CreateInstanceProfile", "", &name)
        .unwrap()
        .unwrap();
    assert!(created.contains("<InstanceProfileId>AIPAABABABABABABABAB</InstanceProfileId>"));
    db.execute_batch("CREATE TRIGGER stale AFTER INSERT ON aws_iam_instance_profile_roles BEGIN UPDATE aws_iam_instance_profile_roles SET role_name=lower(role_name); END;").unwrap();
    assert_eq!(
        call(&mut db, "AddRoleToInstanceProfile", "Viewer", &name)
            .unwrap_err()
            .code,
        "ServiceFailure"
    );
    assert_eq!(
        call(&mut db, "GetInstanceProfile", "", &name).unwrap(),
        Some(created)
    );
    db.execute_batch("DROP TRIGGER stale").unwrap();
    call(&mut db, "AddRoleToInstanceProfile", "viewer", &name).unwrap();
    assert_eq!(
        call(&mut db, "DeleteInstanceProfile", "", &name)
            .unwrap_err()
            .code,
        "DeleteConflict"
    );
    let member = call(&mut db, "GetInstanceProfile", "", &name)
        .unwrap()
        .unwrap();
    assert!(member.contains("<Roles><member><RoleName>Viewer</RoleName>"));
    call(&mut db, "RemoveRoleFromInstanceProfile", "Viewer", &name).unwrap();
    call(&mut db, "DeleteInstanceProfile", "", &name).unwrap();
    assert_eq!(
        call(&mut db, "GetInstanceProfile", "", &name)
            .unwrap_err()
            .code,
        "NoSuchEntity"
    );
}

#[test]
fn profile_cursor_cannot_cross_roles_or_operations() {
    let mut db = crate::schema::test_db().unwrap();
    create(&mut db, "Viewer");
    create(&mut db, "Guest");
    for name in ["Alpha", "Beta"] {
        let fields = [("InstanceProfileName", name)];
        call(&mut db, "CreateInstanceProfile", "", &fields).unwrap();
        call(&mut db, "AddRoleToInstanceProfile", "Viewer", &fields).unwrap();
    }
    let action = "ListInstanceProfilesForRole";
    let page = call(&mut db, action, "Viewer", &[("MaxItems", "1")])
        .unwrap()
        .unwrap();
    let cursor = page
        .split_once("<Marker>")
        .unwrap()
        .1
        .split_once("</Marker>")
        .unwrap()
        .0;
    let next = [("Marker", cursor)];
    assert_eq!(
        call(&mut db, action, "Guest", &next).unwrap_err().code,
        "InvalidInput"
    );
    assert_eq!(
        call(&mut db, "ListInstanceProfiles", "", &next)
            .unwrap_err()
            .code,
        "InvalidInput"
    );
    let last = call(&mut db, action, "viewer", &next).unwrap().unwrap();
    assert!(last.contains("<InstanceProfileName>Beta</InstanceProfileName>"));
    assert!(last.contains("<IsTruncated>false</IsTruncated>"));
}

#[test]
fn guest_attachment_blocks_all_profile_mutations_until_drained() {
    let mut db = crate::schema::test_db().unwrap();
    create(&mut db, "Viewer");
    let fields = [("InstanceProfileName", "Team")];
    call(&mut db, "CreateInstanceProfile", "", &fields).unwrap();
    // The optional guest coordinator adds this table when enabled.
    db.execute_batch(
        "CREATE TABLE IF NOT EXISTS aws_ec2_guest_attachments (
 account TEXT NOT NULL,region TEXT NOT NULL,instance TEXT NOT NULL,
 profile_name TEXT NOT NULL,profile_id TEXT NOT NULL,lease TEXT NOT NULL UNIQUE,
 record TEXT NOT NULL CHECK(length(record)<=32768),
 state TEXT NOT NULL CHECK(state IN ('preparing','attached','seal_pending','locally_drained')),
 revision INTEGER NOT NULL CHECK(revision>0), PRIMARY KEY(account,region,instance));",
    )
    .unwrap();
    db.execute_batch("INSERT INTO aws_ec2_guest_attachments(account,region,instance,profile_name,profile_id,lease,record,state,revision)
    SELECT '000000000000','us-east-1','local',name,profile_id,'lease','{}','attached',1 FROM aws_iam_instance_profiles").unwrap();
    let blocked = |db: &mut Connection, op: &str, role: &str| {
        let error = call(db, op, role, &fields).unwrap_err();
        assert_eq!(error.code, "DeleteConflict");
        assert_eq!(rules::http::status(error.code), 409);
        assert_eq!(
            error.message,
            "Guest attachment must be sealed and drained before profile mutation."
        );
    };
    blocked(&mut db, "DeleteInstanceProfile", "");
    blocked(&mut db, "AddRoleToInstanceProfile", "Viewer");
    db.execute_batch("UPDATE aws_ec2_guest_attachments SET state='locally_drained'")
        .unwrap();
    call(&mut db, "AddRoleToInstanceProfile", "Viewer", &fields).unwrap();
    db.execute_batch("UPDATE aws_ec2_guest_attachments SET state='seal_pending'")
        .unwrap();
    blocked(&mut db, "RemoveRoleFromInstanceProfile", "Viewer");
    db.execute_batch("UPDATE aws_ec2_guest_attachments SET state='locally_drained'")
        .unwrap();
    call(&mut db, "RemoveRoleFromInstanceProfile", "Viewer", &fields).unwrap();
    call(&mut db, "DeleteInstanceProfile", "", &fields).unwrap();
}

#[test]
fn access_metadata_is_bounded_and_markers_belong_to_one_user() {
    let mut db = crate::schema::test_db().unwrap();
    for name in ["Alice", "Bob"] {
        let params = Params::from(BTreeMap::from([("UserName".into(), name.into())]));
        query(
            &mut db,
            &Fixture(name.as_bytes()[0]),
            ADMINISTRATOR,
            "CreateUser",
            &params,
        )
        .1
        .unwrap();
    }
    let mut params = Params::from(BTreeMap::from([("UserName".into(), "alice".into())]));
    for n in 1..=3 {
        let result = query(
            &mut db,
            &Fixture(n),
            ADMINISTRATOR,
            "CreateAccessKey",
            &params,
        )
        .1;
        if n == 3 {
            assert_eq!(result.unwrap_err().code, "LimitExceeded");
        } else {
            let reply = result.unwrap().unwrap();
            assert!(reply.contains("<UserName>Alice</UserName>"));
            assert!(reply.contains("<SecretAccessKey>"));
        }
    }
    params.fields.insert("MaxItems".into(), "1".into());
    let mut page = |params: &Params| {
        query(
            &mut db,
            &Fixture(4),
            ADMINISTRATOR,
            "ListAccessKeys",
            params,
        )
        .1
    };
    let first = page(&params).unwrap().unwrap();
    assert!(!first.contains("SecretAccessKey"));
    let marker = first
        .split_once("<Marker>")
        .unwrap()
        .1
        .split_once("</Marker>")
        .unwrap()
        .0;
    params.fields.insert("Marker".into(), marker.into());
    let last = page(&params).unwrap().unwrap();
    assert!(last.contains("<IsTruncated>false</IsTruncated>"));
    assert!(!last.contains("SecretAccessKey"));
    params.fields.insert("UserName".into(), "Bob".into());
    assert_eq!(page(&params).unwrap_err().code, "ValidationError");
    let columns: String = db
        .query_row(
            "SELECT group_concat(name) FROM pragma_table_info('aws_iam_access_keys')",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(columns, "key_id,user_name,status,created");
}

#[test]
fn advertised_iam_actions_are_routable_and_metadata_only() {
    let caps = capabilities();
    let actions = caps["operations"].as_array().unwrap();
    let mut unique = std::collections::BTreeSet::new();
    for action in actions {
        let name = action.as_str().unwrap();
        assert!(unique.insert(name));
        assert!(rules::fields(name).is_some(), "{name}");
    }
    assert_eq!(unique.len(), 35);
    assert_eq!(caps["trustPolicyBytes"], rules::MAX_DOCUMENT);
    assert_eq!(caps["accessKeyMetadata"], true);
    for key in [
        "accessKeyAuthentication",
        "instanceProfileCredentials",
        "awsManagedPolicyCatalog",
    ] {
        assert_eq!(caps[key], false);
    }
    assert_eq!(
        caps["awsManagedPolicyBuiltins"].as_array().unwrap().len(),
        3
    );
}
