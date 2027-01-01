use http::Request;
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach,
    authorize::Policy,
    dispatch::Dispatcher,
    generate::Entropy,
    load,
    route::Index,
    store::{Row, write},
    table::{Tables, supported},
    value::Failure,
};
use tenka_sim_catalog_network::hooks;
use time::OffsetDateTime;
const MODEL: &str = "network-security-manager";
const REGION: &str = "us-east-1";
const ACCOUNT: &str = "000000000000";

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

fn db() -> Connection {
    let db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    db.execute("INSERT INTO aws_catalog_sequence(id,next) VALUES(1,1)", [])
        .unwrap();
    db
}
fn seed(db: &Connection, kind: &str, n: usize, draft: bool, snapshot: bool) -> String {
    let tx = db.unchecked_transaction().unwrap();
    let id = format!("{n:032}");
    let arn = format!(
        "arn:aws:{MODEL}:{REGION}:{ACCOUNT}:{kind}:{id}{}",
        if snapshot { ":2" } else { "" }
    );
    let mut doc = json!({
        "updatedAt":"2025-01-01T00:00:00Z",
        "published":{
            "firewallType":"WAF", "ruleType":"CONFIGURATION",
            "priority":3, "configuration":{"internal":"hidden"}
        }
    });
    if !snapshot {
        doc["nextVersion"] = json!(3);
    }
    if draft {
        doc["draft"] = json!({"firewallType":"WAF","ruleType":"CONFIGURATION","priority":8});
    }
    write::insert_row(
        &tx,
        &Row {
            service: MODEL.into(),
            region: REGION.into(),
            kind: if snapshot {
                format!("{kind}Snapshot")
            } else {
                kind.into()
            },
            parent: if snapshot { id.clone() } else { String::new() },
            id: if snapshot { "2".into() } else { id },
            name: format!("sample-{n}"),
            arn: arn.clone(),
            seq: write::next_seq(&tx).unwrap(),
            document: attach::document(&doc).unwrap(),
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    arn
}
fn requests(db: &Connection) -> impl Fn(&str, &str, Value, &str, u16) -> Value + '_ {
    let service = load(MODEL)
        .unwrap()
        .with_service_checks()
        .attach(hooks(MODEL))
        .unwrap();
    assert!(!supported(&service, "CreateRule"));
    assert!(!supported(&service, "ListResourceSynchronizationStatuses"));
    let signing = service.model().signing_name().to_owned();
    let index = Index::new(vec![service]).unwrap();
    move |method, path, body, resource, status| {
        let d = Dispatcher {
            index: &index,
            regions: &[REGION.into()],
            default_principal: "user",
        };
        let req = Request::builder()
            .method(method)
            .uri(path)
            .header("x-simulator-service", &signing)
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
                account: ACCOUNT,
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

#[test]
fn summaries_and_snapshots() {
    let db = db();
    let send = requests(&db);
    for (kind, member) in [
        ("rule", "rules"),
        ("template", "templates"),
        ("policy", "policies"),
        ("scope", "scopes"),
        ("deployment", "deployments"),
    ] {
        let arn = seed(&db, kind, 1, true, false);
        let snapshot = seed(&db, kind, 1, false, true);
        seed(&db, kind, 2, false, true);
        let path = format!("/{member}");
        let all = send("GET", &path, Value::Null, "*", 200);
        let item = &all[member][0];
        assert_eq!(item[format!("{kind}Arn")], arn);
        assert_eq!(item["status"], "DRAFT");
        assert_eq!(item["hasPublishedVersion"], true);
        assert_eq!(item["version"], "3");
        assert_eq!(item["updatedAt"], "2025-01-01T00:00:00.000Z");
        if kind == "policy" {
            assert_eq!(item["priority"], 8);
        }
        if kind == "template" {
            assert_eq!(item["templateOwner"], "CUSTOMER");
            assert_eq!(
                send("GET", "/templates?templateOwner=AWS", Value::Null, "*", 200)["templates"],
                json!([])
            );
        }
        let path = format!("/{member}/{arn}/snapshots");
        let result = send("GET", &path, Value::Null, &arn, 200);
        assert_eq!(result["snapshots"].as_array().unwrap().len(), 1);
        let item = &result["snapshots"][0];
        assert_eq!(item[format!("{kind}Arn")], snapshot);
        assert_eq!(item["status"], "ACTIVE");
        assert_eq!(item["version"], "2");
        assert!(item.get("configuration").is_none());
    }
}

#[test]
fn filter_before_paging_and_bind_token() {
    let db = db();
    seed(&db, "rule", 1, false, false);
    seed(&db, "rule", 2, true, false);
    let last = seed(&db, "rule", 3, false, false);
    let send = requests(&db);
    let first = send(
        "GET",
        "/rules?status=ACTIVE&maxResults=1",
        Value::Null,
        "*",
        200,
    );
    assert_eq!(first["rules"][0]["ruleName"], "sample-1");
    let token = first["nextToken"].as_str().unwrap();
    let next = send(
        "GET",
        &format!("/rules?status=ACTIVE&nextToken={token}"),
        Value::Null,
        "*",
        200,
    );
    assert_eq!(next["rules"][0]["ruleArn"], last);
    assert!(next.get("nextToken").is_none());
    send(
        "GET",
        &format!("/rules?status=DRAFT&nextToken={token}"),
        Value::Null,
        "*",
        400,
    );
}

#[test]
fn scoped_reads() {
    let db = db();
    let arn = seed(&db, "rule", 1, false, false);
    let send = requests(&db);
    send("GET", "/rules", Value::Null, &arn, 403);
    send(
        "GET",
        &format!("/rules/{arn}/snapshots"),
        Value::Null,
        "*",
        403,
    );
    send(
        "GET",
        &format!("/rules/{arn}:DRAFT/snapshots"),
        Value::Null,
        &arn,
        400,
    );
    for invalid in [
        arn.replace(REGION, "us-west-2"),
        arn.replace(ACCOUNT, "111111111111"),
        arn.replace(":rule:", ":scope:"),
    ] {
        send(
            "GET",
            &format!("/rules/{invalid}/snapshots"),
            Value::Null,
            &invalid,
            400,
        );
    }
    let missing = format!("{arn}2");
    send(
        "GET",
        &format!("/rules/{missing}/snapshots"),
        Value::Null,
        "*",
        403,
    );
    send(
        "GET",
        &format!("/rules/{missing}/snapshots"),
        Value::Null,
        &missing,
        404,
    );
}

#[test]
fn local_tags() {
    let db = db();
    let arn = seed(&db, "rule", 1, false, false);
    let path = format!("/tags/{arn}");
    let send = requests(&db);
    send("POST", &path, json!({"tags":{"other":"no"}}), "*", 403);
    send("POST", &path, json!({"tags":{"label":"test"}}), &arn, 204);
    assert_eq!(
        send("GET", &path, Value::Null, &arn, 200)["tags"],
        json!({"label":"test"})
    );
    send(
        "DELETE",
        &format!("{path}?tagKeys=label"),
        Value::Null,
        &arn,
        204,
    );
    assert_eq!(
        send("GET", &path, Value::Null, &arn, 200)["tags"],
        json!({})
    );
    send("GET", &format!("{path}:DRAFT"), Value::Null, &arn, 400);
}
