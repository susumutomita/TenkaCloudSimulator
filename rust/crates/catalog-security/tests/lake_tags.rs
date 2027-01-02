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
fn requests(db: &Connection) -> impl Fn(&str, &str, Value, &str, u16) -> Value + '_ {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    let service = load("securitylake")
        .unwrap()
        .with_service_checks()
        .attach(hooks("securitylake"))
        .unwrap();
    for op in [
        "CreateDataLake",
        "UpdateDataLake",
        "CreateSubscriber",
        "ListLogSources",
    ] {
        assert!(!supported(&service, op));
    }
    let index = Index::new(vec![service]).unwrap();
    move |method, path, body, resource, status| {
        let d = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "user",
        };
        let req = Request::builder()
            .method(method)
            .uri(path)
            .header("x-simulator-service", "securitylake")
            .header("content-type", "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                serde_json::to_vec(&body).unwrap()
            })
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
            "{method} {path}: {}",
            String::from_utf8_lossy(rep.body())
        );
        if rep.body().is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(rep.body()).unwrap()
        }
    }
}

const LAKE: &str = "arn:aws:securitylake:us-east-1:000000000000:data-lake/default";
const SUB: &str = "arn:aws:securitylake:us-east-1:000000000000:subscriber/sample";
fn path(arn: &str) -> String {
    format!("/v1/tags/{}", arn.replace('/', "%2F"))
}
fn seed(db: &Connection) {
    db.execute("INSERT INTO aws_securitylake_lakes(region,document,tags,created,updated) VALUES('us-east-1','{}','{}','2025-01-01','2025-01-01')",[]).unwrap();
    db.execute("INSERT INTO aws_securitylake_subscribers(id,region,document,tags,seq) VALUES('sample','us-east-1','{}','{}',1)",[]).unwrap();
}
#[test]
fn distinct_targets_and_sorted_labels() {
    let db = Connection::open_in_memory().unwrap();
    let send = requests(&db);
    assert_eq!(
        send("GET", &path(LAKE), Value::Null, LAKE, 404)["resourceName"],
        LAKE
    );
    assert_eq!(
        send("GET", &path(SUB), Value::Null, SUB, 404)["resourceName"],
        "sample"
    );
    seed(&db);
    for arn in [LAKE, SUB] {
        let url = path(arn);
        send(
            "POST",
            &url,
            json!({"tags":[{"key":"部門","value":"東京"},{"key":"env","value":"sample"}]}),
            arn,
            200,
        );
        assert_eq!(
            send("GET", &url, Value::Null, arn, 200)["tags"],
            json!([{"key":"env","value":"sample"},{"key":"部門","value":"東京"}])
        );
        send(
            "DELETE",
            &format!("{url}?tagKeys=env"),
            Value::Null,
            arn,
            200,
        );
        assert_eq!(
            send("GET", &url, Value::Null, arn, 200)["tags"],
            json!([{"key":"部門","value":"東京"}])
        );
    }
}
#[test]
fn invalid_labels_and_scope_do_not_write() {
    let db = Connection::open_in_memory().unwrap();
    let send = requests(&db);
    seed(&db);
    let url = path(LAKE);
    for tags in [
        json!([{"key":"test","value":"AWS:reserved"}]),
        json!([{"key":"test","value":"bad!"}]),
        json!([{"key":"test","value":"v"},{"key":"test","value":"w"}]),
        json!([{"key":"test","value":"v\n"}]),
    ] {
        send("POST", &url, json!({"tags":tags}), LAKE, 400);
    }
    let input = json!({"tags":[{"key":"extra","value":"v"}]});
    send("POST", &url, input.clone(), "*", 403);
    for other in [
        LAKE.replace("us-east-1", "us-west-2"),
        SUB.replace("000000000000", "111111111111"),
    ] {
        send("POST", &path(&other), input.clone(), &other, 404);
    }
    assert_eq!(send("GET", &url, Value::Null, LAKE, 200)["tags"], json!([]));
    let tags = (0..50)
        .map(|n| json!({"key":format!("k{n:02}"),"value":""}))
        .collect::<Vec<_>>();
    send("POST", &url, json!({"tags":tags}), LAKE, 200);
    send("POST", &url, input, LAKE, 400);
    assert_eq!(
        send("GET", &url, Value::Null, LAKE, 200)["tags"],
        json!(tags)
    );
    assert_eq!(
        send("GET", &path(SUB), Value::Null, SUB, 200)["tags"],
        json!([])
    );
}
