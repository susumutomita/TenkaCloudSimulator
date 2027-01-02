use http::Request;
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    authorize::Policy,
    dispatch::Dispatcher,
    generate::Entropy,
    load,
    route::Index,
    table::{Tables, supported},
    value::Failure,
};
use tenka_sim_catalog_security::hooks;
use time::OffsetDateTime;
const HUB: &str = "arn:aws:securityhub:us-east-1:000000000000:hub/default";
const TAGS: &str = "/tags/arn:aws:securityhub:us-east-1:000000000000:hub%2Fdefault";
struct Fixed;
impl Entropy for Fixed {
    fn fill(&mut self, b: &mut [u8]) -> anyhow::Result<()> {
        b.fill(1);
        Ok(())
    }
}
struct Caller<'a>(&'a str);
impl Policy for Caller<'_> {
    fn decide(&mut self, _: &str, _: &str, resource: &str) -> Result<String, Failure> {
        Ok(if self.0 == resource {
            "allowed"
        } else {
            "explicit-deny"
        }
        .into())
    }
}
fn requests(db: &Connection) -> impl Fn(&str, &str, u16) -> Value + '_ {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    let service = load("securityhub")
        .unwrap()
        .with_service_checks()
        .attach(hooks("securityhub"))
        .unwrap();
    for op in [
        "EnableSecurityHub",
        "DisableSecurityHub",
        "BatchEnableStandards",
        "TagResource",
    ] {
        assert!(!supported(&service, op));
    }
    let index = Index::new(vec![service]).unwrap();
    move |path, resource, status| {
        let d = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "user",
        };
        let req = Request::get(path)
            .header("x-simulator-service", "securityhub")
            .body(vec![])
            .unwrap();
        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut Fixed,
                policy: &mut Caller(resource),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            status,
            "GET {path}: {}",
            String::from_utf8_lossy(rep.body())
        );
        serde_json::from_slice(rep.body()).unwrap()
    }
}
fn fixture(db: &Connection) {
    db.execute("INSERT INTO aws_securityhub_hub(region,subscribed_ms,generator,tags) VALUES('us-east-1',0,'SECURITY_CONTROL',?)",[json!({"label":"sample"}).to_string()]).unwrap();
}
#[test]
fn regional_catalog() {
    let db = Connection::open_in_memory().unwrap();
    let get = requests(&db);
    fixture(&db);
    let first = get("/standards?MaxResults=1", HUB, 200);
    assert_eq!(first["Standards"].as_array().unwrap().len(), 1);
    assert_eq!(
        first["Standards"][0]["StandardsArn"],
        "arn:aws:securityhub:us-east-1::standards/aws-foundational-security-best-practices/v/1.0.0"
    );
    let token = first["NextToken"].as_str().unwrap();
    let next = get(&format!("/standards?NextToken={token}"), HUB, 200);
    assert_eq!(
        next["Standards"][0]["StandardsArn"],
        "arn:aws:securityhub:::ruleset/cis-aws-foundations-benchmark/v/1.2.0"
    );
    assert_eq!(next["Standards"][1]["Name"], "PCI DSS v3.2.1");
    assert_eq!(next["Standards"][1]["EnabledByDefault"], false);
    assert!(next.get("NextToken").is_none());
    get("/standards?NextToken=invalid", HUB, 400);
}
#[test]
fn current_hub_only() {
    let db = Connection::open_in_memory().unwrap();
    let get = requests(&db);
    get("/standards", "*", 403);
    get("/standards", HUB, 401);
    get(TAGS, HUB, 404);
    fixture(&db);
    get(TAGS, "*", 403);
    assert_eq!(get(TAGS, HUB, 200), json!({"Tags":{"label":"sample"}}));
    get(
        &TAGS.replace("us-east-1", "us-west-1"),
        &HUB.replace("us-east-1", "us-west-1"),
        404,
    );
    db.execute("UPDATE aws_securityhub_hub SET disabled_ms=1", [])
        .unwrap();
    get("/standards", HUB, 401);
    get(TAGS, HUB, 404);
}
