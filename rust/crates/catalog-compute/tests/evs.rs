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
use tenka_sim_catalog_compute::hooks;
use time::OffsetDateTime;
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

const ARN: &str = "arn:aws:evs:us-east-1:000000000000:environment/env-0123456789";
fn requests(db: &Connection) -> impl Fn(&str, Value, &str, u16) -> Value + '_ {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    db.execute("INSERT INTO aws_evs_environments(id,region,document,hosts,vlans,tags,created_ms,modified_ms,seq)
 VALUES('env-0123456789','us-east-1','{}','[]','[]','{}',1,2,1)",[]).unwrap();
    let service = load("evs")
        .unwrap()
        .with_service_checks()
        .attach(hooks("evs"))
        .unwrap();
    for op in [
        "CreateEnvironment",
        "CreateEnvironmentHost",
        "DeleteEnvironment",
    ] {
        assert!(!supported(&service, op));
    }
    let index = Index::new(vec![service]).unwrap();
    move |op, body, resource, status| {
        let d = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "user",
        };
        let req = Request::post("/")
            .header("x-amz-target", format!("AmazonElasticVMwareService.{op}"))
            .header("content-type", "application/x-amz-json-1.0")
            .body(serde_json::to_vec(&body).unwrap())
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
            "{op}: {}",
            String::from_utf8_lossy(rep.body())
        );
        if rep.body().is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(rep.body()).unwrap()
        }
    }
}
#[test]
fn labels_are_atomic_at_quota() {
    let db = Connection::open_in_memory().unwrap();
    let send = requests(&db);
    let mut tags = json!({});
    for n in 0..200 {
        tags[format!("k{n}")] = json!("value");
    }
    send(
        "TagResource",
        json!({"resourceArn":ARN,"tags":tags}),
        ARN,
        200,
    );
    let error = send(
        "TagResource",
        json!({"resourceArn":ARN,"tags":{"extra":"no","k0":"no"}}),
        ARN,
        400,
    );
    assert!(error.to_string().contains("ServiceQuotaExceededException"));
    let list = || send("ListTagsForResource", json!({"resourceArn":ARN}), ARN, 200);
    assert_eq!(list()["tags"], tags);
    send(
        "TagResource",
        json!({"resourceArn":ARN,"tags":{"k0":"renamed"}}),
        ARN,
        200,
    );
    assert_eq!(list()["tags"]["k0"], "renamed");
    send(
        "UntagResource",
        json!({"resourceArn":ARN,"tagKeys":["k0","absent"]}),
        ARN,
        200,
    );
    tags.as_object_mut().unwrap().remove("k0");
    assert_eq!(list()["tags"], tags);
}
#[test]
fn resource_scope_and_input() {
    let db = Connection::open_in_memory().unwrap();
    let send = requests(&db);
    for arn in [
        ARN.replace("us-east-1", "us-west-2"),
        ARN.replace("000000000000", "111111111111"),
        ARN.replace("0123456789", "0123456788"),
    ] {
        let result = send("ListTagsForResource", json!({"resourceArn":arn}), &arn, 400);
        assert_eq!(result["resourceType"], "environment");
    }
    let bad = send(
        "TagResource",
        json!({"resourceArn":ARN,"tags":{"AwS:reserved":"v"}}),
        ARN,
        400,
    );
    assert_eq!(bad["reason"], "fieldValidationFailed");
    send(
        "TagResource",
        json!({"resourceArn":ARN,"tags":{"test":"v"}}),
        "*",
        403,
    );
    send(
        "UntagResource",
        json!({"resourceArn":ARN,"tagKeys":["test"]}),
        "*",
        403,
    );
    send("ListTagsForResource", json!({"resourceArn":ARN}), "*", 403);
    assert_eq!(
        send("ListTagsForResource", json!({"resourceArn":ARN}), ARN, 200)["tags"],
        json!({})
    );
}
