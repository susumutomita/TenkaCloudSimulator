use super::*;
use crate::{
    authorize::{Checks, Policy},
    dispatch::Context,
    generate::{Entropy, Environment},
    store::testing::db,
};
use rusqlite::Connection;

struct NoEntropy;
impl Entropy for NoEntropy {
    fn fill(&mut self, _: &mut [u8]) -> anyhow::Result<()> {
        panic!("unexpected entropy")
    }
}
struct Access<'a> {
    seen: &'a mut Vec<String>,
    deny: bool,
}
impl Policy for Access<'_> {
    fn decide(&mut self, _: &str, _: &str, resource: &str) -> std::result::Result<String, Failure> {
        self.seen.push(resource.into());
        Ok(if self.deny { "implicitDeny" } else { "allowed" }.into())
    }
}

fn invoke(
    db: &Connection,
    service: &str,
    name: &str,
    input: &str,
    deny: bool,
    expected: &str,
) -> Result<Fields> {
    let svc = crate::load(service).unwrap();
    let crate::Route::Declared { spec, .. } = svc.route(name) else {
        panic!("missing declaration")
    };
    let call = Context {
        service: &svc,
        name,
        spec,
        request: &http::Request::new(vec![]),
        principal: "caller",
        endpoint: "east",
        region: "east".into(),
        caller_region: "east".into(),
        request_id: "id",
    };
    let input = crate::raw::json_object(input.as_bytes()).unwrap();
    let mut seen = Vec::new();
    let mut policy = Access {
        seen: &mut seen,
        deny,
    };
    let mut auth = Checks::new(&call, &input, "account", &mut policy);
    let mut env = Environment {
        region: "east",
        account: "account",
        principal: "caller",
        now: time::OffsetDateTime::UNIX_EPOCH,
        entropy: &mut NoEntropy,
    };
    let mut lookup = Lookup {
        rds: Default::default(),
        db,
        call: &call,
        input: &input,
        env: &mut env,
        auth: &mut auth,
        owner: None,
        ancestor: None,
    };
    let result = run(
        &mut lookup,
        &mut Projection {
            call: &call,
            hooks: &mut (),
        },
    );
    assert_eq!(seen, [expected]);
    result
}
fn seed(db: &Connection, service: &str, kind: &str) {
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: service.into(),
            kind: kind.into(),
            region: "east".into(),
            id: "id".into(),
            arn: "arn".into(),
            seq: 1,
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
}
fn failure(result: Result<Fields>) -> Failure {
    let Err(Error::Modeled(e)) = result else {
        panic!("expected modeled error")
    };
    e
}

#[test]
fn tag_roundtrip_maps_and_sorted_pairs() {
    for (service, kind, lookup, put, list, remove) in [
        (
            "textract",
            "adapter",
            r#"{"ResourceARN":"arn"}"#,
            r#"{"ResourceARN":"arn","Tags":{"b":"2","a":"1"}}"#,
            r#"{"Tags":{"a":"1","b":"2"}}"#,
            r#"{"ResourceARN":"arn","TagKeys":["a","b"]}"#,
        ),
        (
            "proton",
            "environmentTemplate",
            r#"{"resourceArn":"arn"}"#,
            r#"{"resourceArn":"arn","tags":[{"key":"b","value":"2"},{"key":"a","value":"1"}]}"#,
            r#"{"tags":[{"key":"a","value":"1"},{"key":"b","value":"2"}]}"#,
            r#"{"resourceArn":"arn","tagKeys":["a","b"]}"#,
        ),
        (
            "chime-sdk-voice",
            "voiceConnector",
            r#"{"ResourceARN":"arn"}"#,
            r#"{"ResourceARN":"arn","Tags":[{"Key":"b","Value":"2"},{"Key":"a","Value":"1"}]}"#,
            r#"{"Tags":[{"Key":"a","Value":"1"},{"Key":"b","Value":"2"}]}"#,
            r#"{"ResourceARN":"arn","TagKeys":["a","b"]}"#,
        ),
    ] {
        let db = db();
        seed(&db, service, kind);
        assert!(
            invoke(&db, service, "TagResource", put, false, "arn")
                .unwrap()
                .is_empty()
        );
        assert_eq!(
            invoke(&db, service, "ListTagsForResource", lookup, false, "arn").unwrap(),
            crate::raw::json_object(list.as_bytes()).unwrap()
        );
        assert_eq!(read::find_arn(&db, service, "arn").unwrap().generation, 2);
        invoke(&db, service, "UntagResource", remove, false, "arn").unwrap();
        let r = read::find_arn(&db, service, "arn").unwrap();
        assert!(r.tags.is_empty());
        assert_eq!(r.generation, 3);
    }
}

#[test]
fn authorization_before_missing_scope_and_ses_rejection() {
    let db = db();
    let arn = "arn:aws:cloudhsm:east:account:cluster/cluster-123";
    assert_eq!(
        failure(invoke(
            &db,
            "cloudhsmv2",
            "ListTags",
            r#"{"ResourceId":"cluster-123"}"#,
            true,
            arn
        ))
        .fault
        .kind,
        "denied"
    );
    let domain = "arn:aws:ses:east:account:identity/example.test";
    let input = r#"{"ResourceArn":"arn:aws:ses:east:account:identity/example.test"}"#;
    assert_eq!(
        failure(invoke(
            &db,
            "sesv2",
            "ListTagsForResource",
            input,
            false,
            domain
        ))
        .fault
        .message,
        "Local SES domain identities do not support tags."
    );
    seed(&db, "textract", "adapter");
    db.execute("UPDATE aws_catalog_resources SET region='west'", [])
        .unwrap();
    for (deny, kind) in [(true, "denied"), (false, "notfound")] {
        assert_eq!(
            failure(invoke(
                &db,
                "textract",
                "ListTagsForResource",
                r#"{"ResourceARN":"arn"}"#,
                deny,
                "arn"
            ))
            .fault
            .kind,
            kind
        );
    }
}

#[test]
fn unsupported_limit_and_late_failure_leave_state_unchanged() {
    let db = db();
    seed(&db, "proton", "serviceTemplate");
    assert_eq!(
        failure(invoke(
            &db,
            "proton",
            "ListTagsForResource",
            r#"{"resourceArn":"arn","maxResults":5}"#,
            false,
            "arn"
        ))
        .fault
        .kind,
        "unsupported"
    );
    let tags: Vec<_> = (0..51)
        .map(|i| serde_json::json!({"key":i.to_string(),"value":"v"}))
        .collect();
    let input = serde_json::json!({"resourceArn":"arn","tags":tags}).to_string();
    assert_eq!(
        failure(invoke(&db, "proton", "TagResource", &input, false, "arn"))
            .fault
            .kind,
        "tags"
    );
    db.execute_batch("CREATE TRIGGER test_rollback AFTER UPDATE ON aws_catalog_resources BEGIN SELECT RAISE(FAIL, 'forced rollback'); END;").unwrap();
    assert!(matches!(
        invoke(
            &db,
            "proton",
            "TagResource",
            r#"{"resourceArn":"arn","tags":[{"key":"a","value":"1"}]}"#,
            false,
            "arn"
        ),
        Err(Error::Store(store::Error::Database(_)))
    ));
    assert!(db.is_autocommit());
    let row = read::find_arn(&db, "proton", "arn").unwrap();
    assert_eq!(row.generation, 1);
    assert!(row.tags.is_empty());
}

fn metadata_labels(service: &str, kind: &str, resource: &str, excluded: &str) {
    use crate::{
        dispatch::Dispatcher,
        route::Index,
        table::{Tables, supported},
    };
    use serde_json::json;
    let db = db();
    let svc = crate::load(service).unwrap().with_service_checks();
    assert!(!supported(&svc, excluded));
    let prefix = svc.model().metadata.target_prefix.clone();
    let signing = svc.model().signing_name().to_owned();
    let arn = format!("arn:aws:{signing}:us-east-1:000000000000:{resource}");
    let tx = db.unchecked_transaction().unwrap();
    let row = Row {
        service: service.into(),
        kind: kind.into(),
        id: "sample".into(),
        arn: arn.clone(),
        region: "us-east-1".into(),
        seq: 1,
        document: attach::document(&json!({"name":"sample"})).unwrap(),
        ..Row::default()
    };
    write::insert_row(&tx, &row).unwrap();
    tx.commit().unwrap();
    let index = Index::new(vec![svc]).unwrap();
    let send = |op: &str, target: &str, deny: bool, status: u16| {
        let mut body = Value::Null;
        let req = if let Some(prefix) = &prefix {
            body = json!({"resourceArn":target});
            match op {
                "TagResource" => body["tags"] = json!([{"key":"team","value":"test"}]),
                "UntagResource" => body["tagKeys"] = json!(["team"]),
                _ => {}
            }
            http::Request::post("/")
                .header("x-amz-target", format!("{prefix}.{op}"))
                .header("content-type", "application/x-amz-json-1.0")
        } else {
            let mut path = format!("/tags/{}", target.replace('/', "%2F"));
            let method = match op {
                "TagResource" => {
                    body = if service == "mwaa" {
                        json!({"Tags":{"team":"test"}})
                    } else {
                        json!({"tags":{"team":"test"}})
                    };
                    "POST"
                }
                "UntagResource" => {
                    path.push_str("?tagKeys=team");
                    "DELETE"
                }
                _ => "GET",
            };
            http::Request::builder()
                .method(method)
                .uri(path)
                .header("x-simulator-service", &signing)
                .header("content-type", "application/json")
        }
        .body(if body.is_null() {
            vec![]
        } else {
            serde_json::to_vec(&body).unwrap()
        })
        .unwrap();
        let mut seen = Vec::new();
        let rep = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "caller",
        }
        .serve(
            &req,
            "id",
            &mut Tables {
                db: &db,
                account: "000000000000",
                now: time::OffsetDateTime::UNIX_EPOCH,
                entropy: &mut NoEntropy,
                policy: &mut Access {
                    seen: &mut seen,
                    deny,
                },
                rds: Default::default(),
                quota: None,
                objects: None,
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            status,
            "{service} {op} {}",
            String::from_utf8_lossy(rep.body())
        );
        if service == "opensearchserverless" && !target.contains(":collection/") {
            assert!(seen.is_empty());
        } else {
            assert_eq!(seen, [target]);
        }
        if rep.body().is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(rep.body()).unwrap()
        }
    };
    for op in ["TagResource", "UntagResource", "ListTagsForResource"] {
        send(op, &arn, true, 403);
    }
    send("TagResource", &arn, false, 200);
    let listed = send("ListTagsForResource", &arn, false, 200);
    match service {
        "opensearchserverless" => {
            assert_eq!(listed, json!({"tags":[{"key":"team","value":"test"}]}))
        }
        "mwaa" => assert_eq!(listed, json!({"Tags":{"team":"test"}})),
        _ => assert_eq!(listed, json!({"tags":{"team":"test"}})),
    }
    send("UntagResource", &arn, false, 200);
    let stored = read::find_arn(&db, service, &arn).unwrap();
    assert!(stored.tags.is_empty());
    assert_eq!(stored.document, row.document);
    if service == "opensearchserverless" {
        for op in ["TagResource", "UntagResource", "ListTagsForResource"] {
            send(op, &arn.replace(":collection/", ":other/"), false, 400);
        }
    }
}

#[test]
fn lex_model_labels() {
    metadata_labels("lexv2-models", "bot", "bot/ABCDEFGHIJ", "DescribeBot");
}
#[test]
fn schema_labels() {
    metadata_labels(
        "entityresolution",
        "schemaMapping",
        "schemamapping/sample",
        "StartMatchingJob",
    );
}
#[test]
fn airflow_labels() {
    metadata_labels(
        "mwaa",
        "environment",
        "environment/sample",
        "CreateEnvironment",
    );
}
#[test]
fn collection_labels() {
    metadata_labels(
        "opensearchserverless",
        "collection",
        "collection/abcdefghij1234567890",
        "CreateCollection",
    );
}
