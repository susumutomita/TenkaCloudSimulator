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
use tenka_sim_catalog_integration::hooks;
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
    let service = load("socialmessaging")
        .unwrap()
        .with_service_checks()
        .attach(hooks("socialmessaging"))
        .unwrap();
    for op in [
        "SendWhatsAppMessage",
        "AssociateWhatsAppBusinessAccount",
        "PutWhatsAppBusinessAccountEventDestinations",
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
            .header("x-simulator-service", "social-messaging")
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

const ID: &str = "0123456789abcdef0123456789abcdef";
const ADD: &str = "/v1/tags/tag-resource";
const REMOVE: &str = "/v1/tags/untag-resource";
fn arn(kind: &str) -> String {
    format!("arn:aws:social-messaging:us-east-1:000000000000:{kind}/{ID}")
}
fn path(target: &str) -> String {
    format!("/v1/tags/list?resourceArn={target}")
}
fn seed(db: &Connection) {
    db.execute(
        "INSERT INTO aws_social_wabas(region,id,meta_id,link_ms,destinations,tags)
        VALUES('us-east-1',?,'sample',0,'[]','{}')",
        [ID],
    )
    .unwrap();
    db.execute(
        "INSERT INTO aws_social_phones(region,id,waba,meta_id,number,localization,tags)
        VALUES('us-east-1',?,?,'sample','synthetic','test','{}')",
        [ID, ID],
    )
    .unwrap();
}

#[test]
fn independent_labels() {
    let db = Connection::open_in_memory().unwrap();
    let send = requests(&db);
    seed(&db);
    for kind in ["waba", "phone-number-id"] {
        let target = arn(kind);
        let list = || send("GET", &path(&target), Value::Null, &target, 200);
        assert_eq!(list(), json!({"statusCode":200,"tags":[]}));
        let result = send(
            "POST",
            ADD,
            json!({"resourceArn":target,"tags":[{"key":"team","value":"test"},{"key":"cost"}]}),
            &target,
            200,
        );
        assert_eq!(result, json!({"statusCode":200}));
        assert_eq!(
            list()["tags"],
            json!([{"key":"cost","value":""},{"key":"team","value":"test"}])
        );
        send(
            "POST",
            REMOVE,
            json!({"resourceArn":target,"tagKeys":["team"]}),
            &target,
            200,
        );
        assert_eq!(list()["tags"], json!([{"key":"cost","value":""}]));
    }
}

#[test]
fn refused_changes_leave_tags_intact() {
    let db = Connection::open_in_memory().unwrap();
    let send = requests(&db);
    let target = arn("waba");
    send("GET", &path(&target), Value::Null, "*", 403);
    send("GET", &path(&target), Value::Null, &target, 400);
    seed(&db);
    for wrong in [
        target.replace("us-east-1", "us-west-2"),
        target.replace("000000000000", "111111111111"),
        target.to_uppercase().replace("ARN:", "arn:"),
    ] {
        send("GET", &path(&wrong), Value::Null, &wrong, 400);
    }
    send(
        "POST",
        ADD,
        json!({"resourceArn":target,"tags":[{"key":"label"}]}),
        "*",
        403,
    );
    let many = (0..51)
        .map(|n| json!({"key":format!("label{n}")}))
        .collect::<Vec<_>>();
    for tags in [
        json!(many),
        json!([{"key":"AWS:reserved"}]),
        json!([{"key":"cost"},{"key":"cost"}]),
    ] {
        send(
            "POST",
            ADD,
            json!({"resourceArn":target,"tags":tags}),
            &target,
            400,
        );
    }
    assert_eq!(
        send("GET", &path(&target), Value::Null, &target, 200)["tags"],
        json!([])
    );
}

#[test]
fn linked_records_are_regional_and_read_only() {
    let db = Connection::open_in_memory().unwrap();
    let send = requests(&db);
    let get = |path: &str, scope: &str, status| send("GET", path, Value::Null, scope, status);
    let detail = format!("/v1/whatsapp/waba/details?id=waba-{ID}");
    let number = format!("/v1/whatsapp/waba/phone/details?id=phone-number-id-{ID}");
    let accounts = "/v1/whatsapp/waba/list";
    let target = arn("waba");
    let phone = arn("phone-number-id");
    get(&detail, "*", 403);
    get(&detail, &target, 404);
    get(&number, &phone, 404);
    assert_eq!(get(accounts, "*", 200)["linkedAccounts"], json!([]));
    seed(&db);
    db.execute(
        "UPDATE aws_social_phones SET number='+12065550140',localization='JP'",
        [],
    )
    .unwrap();
    let item = get(&detail, &target, 200);
    assert_eq!(item["account"]["arn"], target);
    assert_eq!(
        item,
        get(
            &format!("/v1/whatsapp/waba/details?id={target}"),
            &target,
            200
        )
    );
    get(&number, &target, 403);
    let result = get(&number, &phone, 200);
    assert_eq!(result["phoneNumber"], item["account"]["phoneNumbers"][0]);
    assert_eq!(
        result["phoneNumber"]["displayPhoneNumber"],
        "+1 206-555-0140"
    );
    assert_eq!(
        result["linkedWhatsAppBusinessAccountId"],
        item["account"]["id"]
    );
    for region in ["us-east-1", "us-west-2"] {
        db.execute(
            "INSERT INTO aws_social_wabas VALUES(?,?,'local-other',1,'[]','{}')",
            [region, &"a".repeat(32)],
        )
        .unwrap();
    }
    get(accounts, &target, 403);
    let page = get(&format!("{accounts}?maxResults=1"), "*", 200);
    assert_eq!(page["linkedAccounts"][0]["arn"], target);
    assert!(page["linkedAccounts"][0].get("phoneNumbers").is_none());
    let token = page["nextToken"].as_str().unwrap();
    let last = get(&format!("{accounts}?nextToken={token}"), "*", 200);
    assert_eq!(last["linkedAccounts"].as_array().unwrap().len(), 1);
    assert_eq!(last["linkedAccounts"][0]["wabaId"], "local-other");
    assert!(last.get("nextToken").is_none());
    get(&format!("{accounts}?nextToken=invalid"), "*", 400);
}
