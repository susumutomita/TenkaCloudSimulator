use super::*;
use time::OffsetDateTime;

struct Fixture;
impl crate::generate::Entropy for Fixture {
    fn fill(&mut self, _: &mut [u8]) -> anyhow::Result<()> {
        panic!("no entropy required")
    }
}
impl crate::authorize::Policy for Fixture {
    fn decide(
        &mut self,
        _: &str,
        _: &str,
        _: &str,
    ) -> std::result::Result<String, crate::value::Failure> {
        Ok("allowed".into())
    }
}

fn call(db: &Connection, name: &str, input: &[u8], ms: i64) -> Result<Fields> {
    let service = crate::load("memorydb").unwrap();
    let crate::Route::Declared { spec, .. } = service.route(name) else {
        panic!("missing operation")
    };
    let call = crate::dispatch::Context {
        service: &service,
        name,
        spec,
        request: &http::Request::new(vec![]),
        principal: "caller",
        endpoint: "region",
        region: "region".into(),
        caller_region: "region".into(),
        request_id: "id",
    };
    let input = crate::raw::json_object(input).unwrap();
    let mut policy = Fixture;
    let mut auth = crate::authorize::Checks::new(&call, &input, "account", &mut policy);
    let mut env = crate::generate::Environment {
        region: "region",
        account: "account",
        principal: "caller",
        now: OffsetDateTime::UNIX_EPOCH + time::Duration::milliseconds(ms),
        entropy: &mut Fixture,
    };
    run(&mut Lookup {
        rds: Default::default(),
        db,
        call: &call,
        input: &input,
        env: &mut env,
        auth: &mut auth,
        owner: None,
        ancestor: None,
    })
}

fn seed(db: &Connection, kind: &str, name: &str, document: &[u8]) {
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: "memorydb".into(),
            region: "region".into(),
            kind: kind.into(),
            id: name.into(),
            name: name.into(),
            arn: format!("arn:aws:memorydb:region:account:{kind}/{name}"),
            seq: write::next_seq(&tx).unwrap(),
            document: crate::raw::json_object(document).unwrap(),
            ..Default::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
}
fn code(result: Result<Fields>) -> String {
    let Error::Modeled(e) = result.unwrap_err() else {
        panic!("expected service error")
    };
    e.code.unwrap()
}
fn rows(db: &Connection, kind: &str) -> Vec<Row> {
    read::list(db, "memorydb", "region", kind, "").unwrap()
}

#[test]
fn changes_are_atomic_and_reciprocal() {
    let db = store::testing::db();
    seed(&db, "user", "one", br#"{"Name":"one"}"#);
    let before = rows(&db, "user");
    assert_eq!(
        code(call(
            &db,
            "CreateACL",
            br#"{"ACLName":"test","UserNames":["one","missing"]}"#,
            0
        )),
        "UserNotFoundFault"
    );
    assert_eq!(before, rows(&db, "user"));
    assert!(rows(&db, "acl").is_empty());
    call(
        &db,
        "CreateACL",
        br#"{"ACLName":"test","UserNames":["one"]}"#,
        100,
    )
    .unwrap();
    let acl = &rows(&db, "acl")[0];
    assert_eq!(status(acl, 2099).unwrap(), "creating");
    assert_eq!(status(acl, 2100).unwrap(), "active");
    assert_eq!(
        strings(rows(&db, "user")[0].document.get("ACLNames")),
        ["test"]
    );
    let update = br#"{"ACLName":"test","UserNamesToRemove":["one"]}"#;
    assert_eq!(
        code(call(&db, "UpdateACL", update, 2099)),
        "InvalidACLStateFault"
    );
    call(&db, "UpdateACL", update, 2100).unwrap();
    assert_eq!(status(&rows(&db, "acl")[0], 2100).unwrap(), "modifying");
    assert_eq!(
        rows(&db, "user")[0].document["ACLNames"],
        Raw::Array(vec![])
    );
    call(
        &db,
        "UpdateACL",
        br#"{"ACLName":"test","UserNamesToAdd":["one"]}"#,
        4100,
    )
    .unwrap();
    call(&db, "DeleteUser", br#"{"UserName":"one"}"#, 4101).unwrap();
    let acl = &rows(&db, "acl")[0];
    assert_eq!(acl.document["UserNames"], Raw::Array(vec![]));
    assert_eq!(status(acl, 4101).unwrap(), "modifying");
    assert!(rows(&db, "user").is_empty());
    call(&db, "DeleteACL", br#"{"ACLName":"test"}"#, 4102).unwrap();
    assert!(rows(&db, "acl").is_empty());
}

#[test]
fn builtin_is_only_on_first_page_and_cluster_prevents_delete() {
    let db = store::testing::db();
    call(&db, "CreateACL", br#"{"ACLName":"private"}"#, 0).unwrap();
    seed(
        &db,
        "cluster",
        "group",
        br#"{"Phase":"active","NumShards":1,"ACLName":"private"}"#,
    );
    let first = call(&db, "DescribeACLs", br#"{"MaxResults":1}"#, 0).unwrap();
    let Raw::Array(first_page) = &first["ACLs"] else {
        panic!()
    };
    let [Raw::Object(builtin)] = first_page.as_slice() else {
        panic!()
    };
    assert_eq!(text(builtin, "Name"), OPEN);
    let next = crate::raw::encode(&Raw::Object(Fields::from([(
        "NextToken".into(),
        first["NextToken"].clone(),
    )])))
    .unwrap();
    let second = call(&db, "DescribeACLs", &next, 0).unwrap();
    let Raw::Array(second_page) = &second["ACLs"] else {
        panic!()
    };
    let [Raw::Object(stored)] = second_page.as_slice() else {
        panic!()
    };
    assert_eq!(text(stored, "Name"), "private");
    assert_eq!(strings(stored.get("Clusters")), ["group"]);
    assert!(!second.contains_key("NextToken"));
    assert_eq!(
        code(call(&db, "DeleteACL", br#"{"ACLName":"private"}"#, 3000)),
        "InvalidACLStateFault"
    );
    assert_eq!(rows(&db, "acl").len(), 1);
}

#[test]
fn reject_duplicate_protected_or_unsupported_requests() {
    let db = store::testing::db();
    assert_eq!(
        code(call(
            &db,
            "CreateACL",
            br#"{"ACLName":"test","UserNames":["a","a"]}"#,
            0
        )),
        "DuplicateUserNameFault"
    );
    assert_eq!(
        code(call(
            &db,
            "UpdateACL",
            br#"{"ACLName":"open-access","UserNamesToAdd":["one"],"UserNamesToRemove":["one"]}"#,
            0
        )),
        "InvalidParameterCombinationException"
    );
    assert_eq!(
        code(call(&db, "DeleteUser", br#"{"UserName":"default"}"#, 0)),
        "InvalidParameterValueException"
    );
    assert_eq!(
        code(call(
            &db,
            "DescribeUsers",
            br#"{"Filters":[],"MaxResults":0}"#,
            0
        )),
        "InvalidParameterCombinationException"
    );
    assert!(rows(&db, "user").is_empty());
}

#[test]
fn named_users_project_builtin_and_legacy_memberships() {
    let db = store::testing::db();
    seed(
        &db,
        "user",
        "legacy",
        br#"{"Name":"legacy","Status":"active"}"#,
    );
    let first = call(&db, "DescribeUsers", br#"{"UserName":"default"}"#, 0).unwrap();
    let Raw::Array(items) = &first["Users"] else {
        panic!()
    };
    let [Raw::Object(user)] = items.as_slice() else {
        panic!()
    };
    assert_eq!(text(user, "AccessString"), "on ~* &* +@all");
    assert_eq!(strings(user.get("ACLNames")), ["open-access"]);
    let legacy = call(&db, "DescribeUsers", br#"{"UserName":"legacy"}"#, 0).unwrap();
    let Raw::Array(items) = &legacy["Users"] else {
        panic!()
    };
    let [Raw::Object(user)] = items.as_slice() else {
        panic!()
    };
    assert_eq!(user["ACLNames"], Raw::Array(vec![]));
    assert!(!rows(&db, "user")[0].document.contains_key("ACLNames"));
}

#[test]
fn invalid_acl_documents_do_not_imply_active() {
    for d in [
        r#"{"Phase":"active","UserNames":null}"#,
        r#"{"UserNames":[]}"#,
        r#"{"Phase":"active","UserNames":[false]}"#,
        r#"{"Phase":"active","UserNames":[],"Since":"3"}"#,
    ] {
        let r = Row {
            document: crate::raw::json_object(d.as_bytes()).unwrap(),
            ..Default::default()
        };
        assert!(matches!(
            status(&r, 5000),
            Err(Error::Store(store::Error::Invalid(BAD)))
        ));
    }
}
