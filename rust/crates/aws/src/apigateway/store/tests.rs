use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::{Host, Task};

#[derive(Default)]
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1_700_000_000_000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.0.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}
const REGION: &str = "us-east-1";
const ID: &str = "0123456789";
const ROOT: &str = "1234567890";
const DEPLOY: &str = "2222222222";
const URI: &str = "arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/arn:aws:lambda:us-east-1:000000000000:function:hello/invocations";

fn setup(tx: &Transaction<'_>, host: &Fixture) -> Api {
    create_api(tx, host, REGION, "demo", "a&b", &BTreeMap::new(), ID, ROOT).unwrap()
}

#[test]
fn stored_projection_region_and_atomic_root() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Fixture::default();
    let tx = db.transaction().unwrap();
    let a = setup(&tx, &host);
    let raw: String = tx
        .query_row("SELECT document FROM aws_apigateway_apis", [], |r| r.get(0))
        .unwrap();
    assert_eq!(
        raw,
        r#"{"id":"0123456789","name":"demo","description":"a\u0026b","createdDate":1700000000,"rootResourceId":"1234567890","endpointConfiguration":{"types":["REGIONAL"]}}"#
    );
    assert_eq!(encode(&a), raw);
    assert_eq!(
        encode(&resource(&tx, REGION, ID, ROOT).unwrap()),
        r#"{"id":"1234567890","path":"/"}"#
    );
    assert_eq!(
        api(&tx, "us-west-2", ID).unwrap_err().0,
        "NotFoundException"
    );
    assert!(apis(&tx, REGION, ID, 1).unwrap().is_empty());
    assert_eq!(apis(&tx, REGION, "", 1).unwrap()[0].id, ID);
    tx.rollback().unwrap();
    assert!(apis(&db, REGION, "", 1).unwrap().is_empty());
    db.execute_batch("CREATE TRIGGER reject_root BEFORE INSERT ON aws_apigateway_resources BEGIN SELECT RAISE(ABORT,'test'); END;").unwrap();
    let tx = db.transaction().unwrap();
    assert!(create_api(&tx, &host, REGION, "demo", "", &BTreeMap::new(), "", "").is_err());
    tx.rollback().unwrap();
    assert!(apis(&db, REGION, "", 1).unwrap().is_empty());
}

#[test]
fn resource_tree_greedy_binding_and_subtree_deletion() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Fixture::default();
    let tx = db.transaction().unwrap();
    setup(&tx, &host);
    let add = |parent: &str, part: &str| create_resource(&tx, &host, REGION, ID, parent, part, "");
    let a = add(ROOT, "a_b").unwrap();
    let b = add(ROOT, "axb").unwrap();
    let proxy = add(&a.id, "{proxy+}").unwrap();
    assert_eq!(proxy.path, "/a_b/{proxy+}");
    assert_eq!(add(&a.id, "{other}").unwrap_err().0, "ConflictException");
    assert_eq!(
        add(&proxy.id, "child").unwrap_err().0,
        "BadRequestException"
    );
    for part in ["", "..", "{param?}", "nested/name"] {
        assert!(add(ROOT, part).is_err());
    }
    let binding = BTreeMap::from([("method.request.path.proxy".into(), true)]);
    assert!(put_method(&tx, REGION, ID, &a.id, "GET", &binding).is_err());
    let method = put_method(&tx, REGION, ID, &proxy.id, "ANY", &binding).unwrap();
    assert_eq!(
        encode(&method),
        r#"{"requestParameters":{"method.request.path.proxy":true},"httpMethod":"ANY","authorizationType":"NONE","apiKeyRequired":false}"#
    );
    assert_eq!(
        put_method(&tx, REGION, ID, &proxy.id, "ANY", &binding)
            .unwrap_err()
            .0,
        "ConflictException"
    );
    assert!(delete_resource(&tx, REGION, ID, ROOT).is_err());
    delete_resource(&tx, REGION, ID, &a.id).unwrap();
    assert!(resource(&tx, REGION, ID, &proxy.id).is_err());
    assert!(resource(&tx, REGION, ID, &b.id).is_ok());
    assert_eq!(resources(&tx, REGION, ID, "", 100).unwrap().len(), 2);
}

#[test]
fn deployment_is_immutable_and_stage_deletion_obeys_waf() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Fixture::default();
    let tx = db.transaction().unwrap();
    setup(&tx, &host);
    let deploy = || create_deployment(&tx, &host, REGION, ID, "", DEPLOY);
    assert_eq!(deploy().unwrap_err().1, "The API contains no methods.");
    put_method(&tx, REGION, ID, ROOT, "GET", &BTreeMap::new()).unwrap();
    assert_eq!(
        deploy().unwrap_err().1,
        "Every deployed method needs an integration."
    );
    let integrate = |uri: &str| put_integration(&tx, REGION, ID, ROOT, "GET", uri);
    assert!(integrate(&URI.replace("us-east-1", "us-west-2")).is_err());
    let config = integrate(URI).unwrap();
    assert_eq!(
        encode(&config),
        format!(
            r#"{{"type":"AWS_PROXY","httpMethod":"POST","uri":"{URI}","timeoutInMillis":29000}}"#
        )
    );
    deploy().unwrap();
    integrate(&URI.replace("hello", "other")).unwrap();
    let (_, frozen) = deployment(&tx, REGION, ID, DEPLOY).unwrap();
    assert_eq!(
        frozen[0].resource_methods["GET"]
            .method_integration
            .as_ref()
            .unwrap()
            .uri,
        URI
    );
    let add = |name: &str| create_stage(&tx, &host, REGION, ID, name, DEPLOY, &BTreeMap::new());
    let prod = add("prod").unwrap();
    assert_eq!(
        encode(&prod),
        r#"{"stageName":"prod","deploymentId":"2222222222","createdDate":1700000000,"lastUpdatedDate":1700000000}"#
    );
    for i in 1..10 {
        add(&format!("test{i}")).unwrap();
    }
    assert_eq!(add("prod").unwrap_err().0, "ConflictException");
    assert_eq!(add("dev").unwrap_err().0, "LimitExceededException");
    tx.execute(
        "INSERT INTO aws_wafv2_acls VALUES(?,'acl','name','{}','token')",
        [REGION],
    )
    .unwrap();
    tx.execute(
        "INSERT INTO aws_wafv2_associations VALUES(?,'arn','acl',?,'prod')",
        [REGION, ID],
    )
    .unwrap();
    assert_eq!(
        delete_stage(&tx, REGION, ID, "prod").unwrap_err().0,
        "ConflictException"
    );
    assert_eq!(
        delete_api(&tx, REGION, ID).unwrap_err().0,
        "ConflictException"
    );
    assert!(stage(&tx, REGION, ID, "prod").is_ok());
    tx.execute("DELETE FROM aws_wafv2_associations", [])
        .unwrap();
    delete_stage(&tx, REGION, ID, "prod").unwrap();
    delete_api(&tx, REGION, ID).unwrap();
    assert!(deployment(&tx, REGION, ID, DEPLOY).is_err());
    assert!(resource(&tx, REGION, ID, ROOT).is_err());
}

#[test]
fn invalid_metadata_and_corrupt_documents_are_refused() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = Fixture::default();
    let tags = BTreeMap::from([("AwS:tag".into(), "v".into())]);
    assert_eq!(
        create_api(&tx, &host, REGION, "demo", "", &tags, "", "")
            .unwrap_err()
            .1,
        "Invalid or reserved API tag."
    );
    setup(&tx, &host);
    tx.execute("UPDATE aws_apigateway_resources SET document='invalid'", [])
        .unwrap();
    assert!(resources(&tx, REGION, ID, "", 1).is_err());
    assert!(create_deployment(&tx, &host, REGION, ID, "", "").is_err());
    tx.execute(
        "UPDATE aws_apigateway_apis SET document=replace(document,?,'wrong-id')",
        [ID],
    )
    .unwrap();
    assert_eq!(
        api(&tx, REGION, ID).unwrap_err().0,
        "InternalServerErrorException"
    );
}
