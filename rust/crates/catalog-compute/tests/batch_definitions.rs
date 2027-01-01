//! Exercise the job definitions without the shared catalog dispatcher.
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_catalog_compute::batch::{Definitions, Error};

const ARN: &str = "arn:aws:batch:us-east-1:000000000000:job-definition/metadata";
fn open(file: &tempfile::NamedTempFile) -> Connection {
    let db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    db.execute(
        "INSERT INTO aws_catalog_sequence VALUES(1,?)",
        [tenka_sim_rules::aws::NEXT_SEQUENCE],
    )
    .unwrap();
    db
}
type Outcome = Result<Value, Error>;
/// Give each request its own transaction, as the catalog does.
struct Service<'a> {
    db: &'a mut Connection,
    region: &'a str,
}
impl Service<'_> {
    fn request(&mut self, run: impl FnOnce(&Definitions<'_>) -> Outcome) -> Outcome {
        let tx = self.db.transaction().unwrap();
        let result = run(&definitions(&tx, self.region))?;
        tx.commit().unwrap();
        Ok(result)
    }
    fn register(&mut self, input: &Value, check: impl FnMut(&str, &str) -> bool) -> Outcome {
        self.request(|s| s.register(input, check))
    }
    fn deregister(&mut self, input: &Value, check: impl FnMut(&str, &str) -> bool) -> Outcome {
        self.request(|s| s.deregister(input, check))
    }
    fn describe(&mut self, input: &Value, check: impl FnMut(&str, &str) -> bool) -> Outcome {
        self.request(|s| s.describe(input, check))
    }
}
fn definitions<'a>(db: &'a Connection, region: &'a str) -> Definitions<'a> {
    Definitions {
        db,
        region,
        account: "000000000000",
    }
}
fn service(db: &mut Connection) -> Service<'_> {
    Service {
        db,
        region: "us-east-1",
    }
}
fn input() -> Value {
    json!({"jobDefinitionName":"metadata","type":"container","containerProperties":{"image":"example.invalid/fixture:1","resourceRequirements":[{"type":"MEMORY","value":"512"},{"type":"VCPU","value":"1"}]}})
}
fn allow(action: &str, target: &str) -> bool {
    match action {
        "batch:RegisterJobDefinition" => target == ARN,
        "batch:DeregisterJobDefinition" => target == format!("{ARN}:1"),
        "batch:DescribeJobDefinitions" => target == "*",
        _ => false,
    }
}
// Captured from the Go catalog newHarness(t, batch).rest("batch","POST",
// "/v1/"+operation,input), main f3f4e8cb. Reopen before every Rust operation.
fn replay(file: &tempfile::NamedTempFile, pairs: &str, check: fn(&str, &str) -> bool) -> usize {
    drop(open(file));
    let mut count = 0;
    for line in pairs.lines() {
        let (op, input, expected): (String, Value, Value) = serde_json::from_str(line).unwrap();
        let mut db = Connection::open(file.path()).unwrap();
        let mut s = service(&mut db);
        let result = match op.as_str() {
            "registerjobdefinition" => s.register(&input, check),
            "describejobdefinitions" => s.describe(&input, check),
            "deregisterjobdefinition" => s.deregister(&input, check),
            _ => panic!("unexpected operation"),
        };
        if let Some(message) = expected.get("message") {
            assert_eq!(expected, json!({"message":message}), "{op} {input}");
            assert_eq!(
                result,
                Err(Error::Invalid(message.as_str().unwrap().to_owned())),
                "{op} {input}"
            );
        } else {
            assert_eq!(result, Ok(expected), "{op} {input}");
        }
        count += 1;
    }
    count
}

#[test]
fn go_fargate_and_multiple_families_survive_reopen() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let count = replay(
        &file,
        include_str!("batch_definition_settings.jsonl"),
        |a, t| {
            let prefix = "arn:aws:batch:us-east-1:000000000000:job-definition/";
            match a {
                "batch:RegisterJobDefinition" => {
                    matches!(t.strip_prefix(prefix), Some("scheduled" | "sibling"))
                }
                "iam:PassRole" => t == "arn:aws:iam::000000000000:role/demo",
                "batch:DescribeJobDefinitions" => t == "*",
                "batch:DeregisterJobDefinition" => t == format!("{prefix}scheduled:1"),
                _ => false,
            }
        },
    );
    assert_eq!(count, 17);
}

#[test]
fn go_metadata_responses_survive_reopen() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let count = replay(
        &file,
        include_str!("batch_definitions.jsonl"),
        |action, target| {
            allow(action, target)
                || (action == "batch:DeregisterJobDefinition" && target == format!("{ARN}:9"))
        },
    );
    assert_eq!(count, 7);
    let mut db = Connection::open(file.path()).unwrap();
    let mut s = service(&mut db);
    assert_eq!(s.register(&input(), allow).unwrap()["revision"], 3);
    let selected = s
        .describe(
            &json!({"jobDefinitions":["metadata:1","metadata:1",format!("{ARN}:3"),"missing:1"]}),
            allow,
        )
        .unwrap();
    assert_eq!(selected["jobDefinitions"].as_array().unwrap().len(), 2);
    assert_eq!(selected["jobDefinitions"][0]["status"], "INACTIVE");
    assert_eq!(selected["jobDefinitions"][1]["revision"], 3);
    assert!(matches!(
        s.deregister(&json!({"jobDefinition":format!("{ARN}:1")}), allow),
        Err(Error::Invalid(_))
    ));
}
#[test]
fn checks_precede_writes_and_reads() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = open(&file);
    let mut s = service(&mut db);
    assert_eq!(s.describe(&json!({}), |_, _| false), Err(Error::Denied));
    assert_eq!(s.register(&input(), |_, _| false), Err(Error::Denied));
    let role = "arn:aws:iam::000000000000:role/demo";
    let mut v = input();
    v["platformCapabilities"] = json!(["FARGATE"]);
    v["containerProperties"]["resourceRequirements"][1]["value"] = json!("0.25");
    assert!(matches!(s.register(&v, allow), Err(Error::Invalid(_))));
    v["containerProperties"]["executionRoleArn"] = json!(role);
    v["retryStrategy"] =
        json!({"attempts":2,"evaluateOnExit":[{"action":"retry","onExitCode":"1*"}]});
    v["parameters"] = json!({"mode":"demo"});
    v["timeout"] = json!({"attemptDurationSeconds":60});
    assert_eq!(s.register(&v, allow), Err(Error::Denied));
    let mut actions = Vec::new();
    let saved = s
        .register(&v, |a, t| {
            actions.push(a.to_owned());
            allow(a, t) || (a == "iam:PassRole" && t == role)
        })
        .unwrap();
    assert_eq!(actions, ["iam:PassRole", "batch:RegisterJobDefinition"]);
    assert_eq!(saved["revision"], 1);
    assert_eq!(
        s.deregister(&json!({"jobDefinition":"metadata:1"}), |_, _| false),
        Err(Error::Denied)
    );
    let rows = s.describe(&json!({"status":"ACTIVE"}), allow).unwrap();
    for key in [
        "platformCapabilities",
        "containerProperties",
        "retryStrategy",
        "parameters",
        "timeout",
    ] {
        assert_eq!(rows["jobDefinitions"][0][key], v[key]);
    }
}
#[test]
fn stale_generation_keeps_tags_and_status() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = open(&file);
    service(&mut db).register(&input(), allow).unwrap();
    let id = json!({"jobDefinition":"metadata:1"});
    let tx = db.transaction().unwrap();
    let changed = definitions(&tx, "us-east-1").deregister(&id, |a, t| {
        tx.execute(
            "UPDATE aws_catalog_resources SET tags=?,generation=generation+1 WHERE arn=?",
            (json!({"demo":"kept"}).to_string(), t),
        )
        .unwrap();
        allow(a, t)
    });
    assert_eq!(changed, Err(Error::Conflict));
    tx.commit().unwrap();
    let mut s = service(&mut db);
    s.deregister(&id, allow).unwrap();
    assert_eq!(
        s.describe(&json!({"status":"INACTIVE"}), allow).unwrap()["jobDefinitions"][0]["tags"],
        json!({"demo":"kept"})
    );
}
#[test]
fn retained_limit_is_regional_and_tokens_are_scoped() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = open(&file);
    let mut s = service(&mut db);
    for i in 1..=50 {
        assert_eq!(s.register(&input(), allow).unwrap()["revision"], i);
    }
    let page = s
        .describe(&json!({"status":"ACTIVE","maxResults":1}), allow)
        .unwrap();
    let token = &page["nextToken"];
    for filter in [
        json!({"status":"INACTIVE","nextToken":token}),
        json!({"jobDefinitions":["metadata:1"],"maxResults":1}),
        json!({"jobDefinitions":[]}),
        json!({"status":"OTHER"}),
        json!({"maxResults":101}),
    ] {
        assert!(matches!(s.describe(&filter, allow), Err(Error::Invalid(_))));
    }
    s.deregister(&json!({"jobDefinition":"metadata:1"}), allow)
        .unwrap();
    assert!(matches!(s.register(&input(), allow), Err(Error::Limit(_))));
    s.region = "us-west-2";
    assert!(matches!(
        s.describe(&json!({"status":"ACTIVE","nextToken":token}), allow),
        Err(Error::Invalid(_))
    ));
    assert_eq!(
        s.register(&input(), |a, t| a == "batch:RegisterJobDefinition"
            && t == ARN.replace("east-1", "west-2"))
            .unwrap()["revision"],
        1
    );
}
#[test]
fn invalid_settings_and_oversize_documents_leave_no_sequence_gap() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = open(&file);
    let mut s = service(&mut db);
    for (key, val) in [
        ("image", json!("invalid image")),
        (
            "environment",
            json!([{"name":"AWS_BATCH_LOCAL","value":"x"}]),
        ),
        (
            "resourceRequirements",
            json!([{"type":"MEMORY","value":"04"},{"type":"VCPU","value":"1"}]),
        ),
        ("privileged", json!(true)),
    ] {
        let mut v = input();
        v["containerProperties"][key] = val;
        assert!(matches!(s.register(&v, allow), Err(Error::Invalid(_))));
    }
    for (key, val) in [
        ("timeout", json!({"attemptDurationSeconds":59})),
        ("retryStrategy", json!({"attempts":11})),
        (
            "retryStrategy",
            json!({"attempts":2,"evaluateOnExit":[{"action":"EXIT","onExitCode":"z"}]}),
        ),
        ("type", json!("multinode")),
    ] {
        let mut v = input();
        v[key] = val;
        assert!(matches!(s.register(&v, allow), Err(Error::Invalid(_))));
    }
    let mut v = input();
    v["parameters"] = json!({"demo":"&".repeat(12000)});
    assert!(matches!(s.register(&v, allow), Err(Error::Limit(_))));
    assert_eq!(s.register(&input(), allow).unwrap()["revision"], 1);
    assert_eq!(
        db.query_row("SELECT seq FROM aws_catalog_resources", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        1
    );
}

#[test]
fn registration_uses_latest_committed_revision_after_authorization() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = open(&file);
    let tx = db.transaction().unwrap();
    let s = definitions(&tx, "us-east-1");
    let response = s
        .register(&input(), |a, t| {
            assert_eq!(s.register(&input(), allow).unwrap()["revision"], 1);
            allow(a, t)
        })
        .unwrap();
    assert_eq!(response["revision"], 2);
    tx.commit().unwrap();
    db.execute(
        "UPDATE aws_catalog_resources SET document=json_set(document,'$.revision',0) WHERE seq=1",
        [],
    )
    .unwrap();
    assert_eq!(
        service(&mut db).register(&input(), allow),
        Err(Error::Storage)
    );
    assert_eq!(
        db.query_row("SELECT next FROM aws_catalog_sequence", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        3
    );
}

#[test]
fn corrupt_tags_block_partial_pages_and_writes_across_reopen() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = open(&file);
    let mut s = service(&mut db);
    for _ in 0..3 {
        s.register(&input(), allow).unwrap();
    }
    db.execute(
        "UPDATE aws_catalog_resources SET tags=? WHERE seq=1",
        [r#"{"demo":123}"#],
    )
    .unwrap();
    drop(db);

    let mut db = Connection::open(file.path()).unwrap();
    let mut s = service(&mut db);
    assert_eq!(
        s.describe(&json!({"jobDefinitions":["metadata:2"]}), allow),
        Err(Error::Storage)
    );
    assert_eq!(s.register(&input(), allow), Err(Error::Storage));
    assert_eq!(
        s.deregister(&json!({"jobDefinition":"metadata:1"}), allow),
        Err(Error::Storage)
    );
    drop(db);
    let db = Connection::open(file.path()).unwrap();
    let unchanged: bool = db
        .query_row(
            "SELECT tags=? AND generation=1 AND json_extract(document,'$.status')='ACTIVE'
          AND (SELECT next FROM aws_catalog_sequence)=4 FROM aws_catalog_resources WHERE seq=1",
            [r#"{"demo":123}"#],
            |r| r.get(0),
        )
        .unwrap();
    assert!(unchanged);
}

#[test]
fn failed_deregistration_does_not_consume_a_generation() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = open(&file);
    let mut s = service(&mut db);
    s.register(&input(), allow).unwrap();
    let before = s.describe(&json!({}), allow).unwrap();
    let by_id = json!({"jobDefinition":"metadata:1"});
    s.db.execute_batch(
        "CREATE TEMP TRIGGER refuse_update BEFORE UPDATE ON aws_catalog_resources
        BEGIN SELECT RAISE(ABORT,'fixture write failure'); END;",
    )
    .unwrap();
    assert_eq!(s.deregister(&by_id, allow), Err(Error::Storage));
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let mut s = service(&mut db);
    assert_eq!(s.describe(&json!({}), allow).unwrap(), before);
    s.deregister(&by_id, allow).unwrap();
    assert!(matches!(
        s.deregister(&by_id, allow),
        Err(Error::Invalid(_))
    ));
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    assert_eq!(
        db.query_row(
            "SELECT generation FROM aws_catalog_resources WHERE seq=1",
            [],
            |r| r.get::<_, i64>(0)
        )
        .unwrap(),
        2
    );
    let mut s = service(&mut db);
    assert_eq!(s.register(&input(), allow).unwrap()["revision"], 2);
    let all = s.describe(&json!({}), allow).unwrap();
    assert_eq!(all["jobDefinitions"][0]["status"], "INACTIVE");
    assert_eq!(all["jobDefinitions"][1]["status"], "ACTIVE");
}
