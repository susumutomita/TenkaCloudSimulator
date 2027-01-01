use super::*;
use crate::{
    authorize::{Checks, Policy},
    generate::{Entropy, Environment},
    store::{testing::db, write::insert_row},
};
use rusqlite::Connection;

struct NoEntropy;
impl Entropy for NoEntropy {
    fn fill(&mut self, _: &mut [u8]) -> anyhow::Result<()> {
        panic!("lists do not issue identifiers")
    }
}

#[derive(Default)]
struct Decisions {
    calls: Vec<String>,
    deny: bool,
}
impl Policy for Decisions {
    fn decide(&mut self, _: &str, _: &str, arn: &str) -> std::result::Result<String, Failure> {
        self.calls.push(arn.into());
        Ok(if self.deny { "implicitDeny" } else { "allowed" }.into())
    }
}

fn check(
    db: &Connection,
    service: &str,
    name: &str,
    input: BTreeMap<String, Canonical>,
    policy: &mut Decisions,
) -> Result<Fields> {
    let service = crate::load(service).unwrap();
    let crate::Route::Declared { spec, .. } = service.route(name) else {
        panic!()
    };
    let res = service
        .definition()
        .resources
        .iter()
        .find(|r| r["Kind"] == spec["Resource"])
        .unwrap();
    let call = Context {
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
    let fields = input
        .iter()
        .map(|(k, v)| (k.clone(), v.stored().unwrap()))
        .collect();
    let mut auth = Checks::new(&call, &fields, "account", policy);
    let mut env = Environment {
        region: "region",
        account: "account",
        principal: "caller",
        now: time::OffsetDateTime::UNIX_EPOCH,
        entropy: &mut NoEntropy,
    };
    let mut q = Lookup {
        rds: Default::default(),
        db,
        call: &call,
        input: &fields,
        env: &mut env,
        auth: &mut auth,
        owner: None,
        ancestor: None,
    };
    run(
        &mut q,
        res,
        &input,
        &mut Projection {
            call: &call,
            hooks: &mut (),
        },
    )
}

fn fields(raw: &str) -> Fields {
    crate::raw::json_object(raw.as_bytes()).unwrap()
}
fn rows(service: &str, kind: &str, documents: &[&str]) -> Connection {
    let mut conn = db();
    let tx = conn.transaction().unwrap();
    for (i, doc) in documents.iter().enumerate() {
        let id = (i + 1).to_string();
        insert_row(
            &tx,
            &Row {
                service: service.into(),
                kind: kind.into(),
                region: "region".into(),
                id: id.clone(),
                name: id.clone(),
                arn: format!("arn:{id}"),
                seq: i as i64 + 1,
                document: fields(doc),
                ..Default::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    conn
}
fn string(v: &str) -> Canonical {
    Canonical::String(v.into())
}
fn fault(r: Result<Fields>) -> Fault {
    let Error::Modeled(err) = r.unwrap_err() else {
        panic!()
    };
    err.fault
}

#[test]
fn textract_checks_admission_before_iam_and_iam_before_cursor() {
    let conn = db();
    let mut policy = Decisions {
        deny: true,
        ..Default::default()
    };
    for (key, value, kind) in [
        ("AfterCreationTime", string("ignored"), "unsupported"),
        ("MaxResults", Canonical::Integer(0), "validation"),
        ("NextToken", string("invalid"), "denied"),
    ] {
        assert_eq!(
            fault(check(
                &conn,
                "textract",
                "ListAdapters",
                [(key.into(), value)].into(),
                &mut policy
            ))
            .kind,
            kind
        );
    }
    assert_eq!(
        policy.calls,
        ["arn:aws:textract:region:account:/adapters/*"]
    );
    policy.deny = false;
    assert_eq!(
        fault(check(
            &conn,
            "textract",
            "ListAdapters",
            [("NextToken".into(), string("bad"))].into(),
            &mut policy
        ))
        .kind,
        "token"
    );
}

#[test]
fn textract_projects_only_summary_and_cursor_survives_limit_change() {
    let conn = rows(
        "textract",
        "adapter",
        &[
            r#"{"AdapterId":"id1","Description":"hidden"}"#,
            r#"{"AdapterId":"id2"}"#,
        ],
    );
    let mut policy = Decisions::default();
    let mut page = check(
        &conn,
        "textract",
        "ListAdapters",
        [("MaxResults".into(), Canonical::Integer(1))].into(),
        &mut policy,
    )
    .unwrap();
    let Some(Raw::String(token)) = page.remove("NextToken") else {
        panic!()
    };
    assert_eq!(page, fields(r#"{"Adapters":[{"AdapterId":"id1"}]}"#));
    let page = check(
        &conn,
        "textract",
        "ListAdapters",
        [
            ("NextToken".into(), string(&token)),
            ("MaxResults".into(), Canonical::Integer(2)),
        ]
        .into(),
        &mut policy,
    )
    .unwrap();
    assert_eq!(page, fields(r#"{"Adapters":[{"AdapterId":"id2"}]}"#));
}

#[test]
fn proton_and_chime_list_only_requested_kinds() {
    for (service, kind, op, doc, expected) in [
        (
            "proton",
            "environmentTemplate",
            "ListEnvironmentTemplates",
            r#"{"name":"env"}"#,
            r#"{"templates":[{"name":"env"}]}"#,
        ),
        (
            "proton",
            "serviceTemplate",
            "ListServiceTemplates",
            r#"{"name":"svc"}"#,
            r#"{"templates":[{"name":"svc"}]}"#,
        ),
        (
            "chime-sdk-voice",
            "voiceConnector",
            "ListVoiceConnectors",
            r#"{"Name":"voice"}"#,
            r#"{"VoiceConnectors":[{"Name":"voice"}]}"#,
        ),
        (
            "chime-sdk-voice",
            "voiceConnectorGroup",
            "ListVoiceConnectorGroups",
            r#"{"Name":"group"}"#,
            r#"{"VoiceConnectorGroups":[{"Name":"group"}]}"#,
        ),
        (
            "chime-sdk-voice",
            "sipMediaApplication",
            "ListSipMediaApplications",
            r#"{"Name":"sip"}"#,
            r#"{"SipMediaApplications":[{"Name":"sip"}]}"#,
        ),
    ] {
        let conn = rows(service, kind, &[doc]);
        assert_eq!(
            check(
                &conn,
                service,
                op,
                BTreeMap::new(),
                &mut Decisions::default()
            )
            .unwrap(),
            fields(expected)
        );
    }
}
#[test]
fn names_preserve_duplicates_and_project_failure_items() {
    let conn = rows(
        "resource-explorer-2",
        "view",
        &[r#"{"ViewArn":"arn:1"}"#, r#"{"ViewArn":"arn:2"}"#],
    );
    let names = Canonical::Array(["arn:2", "absent", "arn:1", "arn:2"].map(string).to_vec());
    let out = check(
        &conn,
        "resource-explorer-2",
        "BatchGetView",
        [("ViewArns".into(), names)].into(),
        &mut Decisions::default(),
    )
    .unwrap();
    assert_eq!(
        out,
        fields(
            r#"{"Views":[{"ViewArn":"arn:2"},{"ViewArn":"arn:1"},{"ViewArn":"arn:2"}],"Errors":[{"ViewArn":"absent","ErrorMessage":"The view does not exist."}]}"#
        )
    );
}
#[test]
fn appflow_profile_names_and_stored_filter_intersect() {
    let conn = rows(
        "appflow",
        "connectorProfile",
        &[
            r#"{"connectorType":"a"}"#,
            r#"{"connectorType":"b"}"#,
            r#"{"connectorType":"b","connectorLabel":"hidden"}"#,
        ],
    );
    let mut policy = Decisions::default();
    let out = check(
        &conn,
        "appflow",
        "DescribeConnectorProfiles",
        [
            (
                "connectorProfileNames".into(),
                Canonical::Array(vec![string("1"), string("2")]),
            ),
            ("connectorType".into(), string("b")),
        ]
        .into(),
        &mut policy,
    )
    .unwrap();
    assert_eq!(
        out,
        fields(r#"{"connectorProfileDetails":[{"connectorType":"b"}]}"#)
    );
    assert_eq!(policy.calls, ["*"]);
}

fn inventory(
    db: &Connection,
    model: &str,
    path: &str,
    input: Value,
    expected: &str,
    status: u16,
) -> Value {
    use crate::{
        dispatch::Dispatcher,
        route::Index,
        table::{Tables, supported},
    };
    let service = crate::load(model).unwrap().with_service_checks();
    if model == "lexv2-models" {
        for op in [
            "DescribeBot",
            "ListBotLocales",
            "CreateBotAlias",
            "BuildBotLocale",
        ] {
            assert!(!supported(&service, op), "{op}");
        }
    } else {
        assert!(!supported(&service, "CreateEnvironment"));
    }
    let req = http::Request::builder()
        .method(if model == "mwaa" { "GET" } else { "POST" })
        .uri(path)
        .header("x-simulator-service", service.model().signing_name())
        .header("content-type", "application/json")
        .body(if input.is_null() {
            vec![]
        } else {
            serde_json::to_vec(&input).unwrap()
        })
        .unwrap();
    let index = Index::new(vec![service]).unwrap();
    let mut policy = Decisions {
        deny: status == 403,
        ..Default::default()
    };
    let rep = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    }
    .serve(
        &req,
        "request",
        &mut Tables {
            db,
            account: "000000000000",
            now: time::OffsetDateTime::UNIX_EPOCH,
            entropy: &mut NoEntropy,
            policy: &mut policy,
            rds: Default::default(),
            quota: None,
            objects: None,
            audit: &mut |_, _| {},
        },
    );
    assert_eq!(
        rep.status(),
        status,
        "{path} {}",
        String::from_utf8_lossy(rep.body())
    );
    assert_eq!(policy.calls, [expected]);
    serde_json::from_slice(rep.body()).unwrap()
}

#[test]
fn bot_and_alias_inventory_respects_parent() {
    use serde_json::json;
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    let bot = "arn:aws:lex:us-east-1:000000000000:bot/ABCDEFGHIJ";
    for (seq, kind, id, parent, doc) in [
        (
            1,
            "bot",
            "ABCDEFGHIJ",
            "",
            json!({"botId":"ABCDEFGHIJ","botName":"sample","description":"test","extra":"omit"}),
        ),
        (
            2,
            "botAlias",
            "1234567890",
            "ABCDEFGHIJ",
            json!({"botAliasId":"1234567890","botAliasName":"alias","extra":"omit"}),
        ),
        (
            3,
            "botAlias",
            "1234567891",
            "KLMNOPQRST",
            json!({"botAliasId":"1234567891","botAliasName":"other"}),
        ),
    ] {
        insert_row(
            &tx,
            &Row {
                service: "lexv2-models".into(),
                region: "us-east-1".into(),
                kind: kind.into(),
                id: id.into(),
                name: id.into(),
                parent: parent.into(),
                arn: if kind == "bot" {
                    bot.into()
                } else {
                    format!("arn:aws:lex:us-east-1:000000000000:bot-alias/{parent}/{id}")
                },
                document: crate::attach::document(&doc).unwrap(),
                seq,
                ..Default::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    let model = "lexv2-models";
    let bots = inventory(
        &db,
        model,
        "/bots/",
        json!({}),
        "arn:aws:lex:us-east-1:000000000000:bot/*",
        200,
    );
    assert_eq!(
        bots["botSummaries"],
        json!([{"botId":"ABCDEFGHIJ","botName":"sample","description":"test"}])
    );
    let path = "/bots/ABCDEFGHIJ/botaliases/";
    inventory(&db, model, path, json!({}), bot, 403);
    let aliases = inventory(&db, model, path, json!({}), bot, 200);
    assert_eq!(
        aliases["botAliasSummaries"],
        json!([{"botAliasId":"1234567890","botAliasName":"alias"}])
    );
}

#[test]
fn airflow_environment_names_only() {
    use serde_json::json;
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    for (seq, name) in [(1, "alpha"), (2, "beta")] {
        insert_row(
            &tx,
            &Row {
                service: "mwaa".into(),
                region: "us-east-1".into(),
                kind: "environment".into(),
                id: name.into(),
                name: name.into(),
                arn: format!("arn:aws:airflow:us-east-1:000000000000:environment/{name}"),
                document: crate::attach::document(&json!({"Name":name,"extra":"omit"})).unwrap(),
                seq,
                ..Default::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    let target = "arn:aws:airflow:us-east-1:000000000000:environment/*";
    inventory(&db, "mwaa", "/environments", Value::Null, target, 403);
    let first = inventory(
        &db,
        "mwaa",
        "/environments?MaxResults=1",
        Value::Null,
        target,
        200,
    );
    assert_eq!(first["Environments"], json!(["alpha"]));
    let token = first["NextToken"].as_str().unwrap();
    let second = inventory(
        &db,
        "mwaa",
        &format!("/environments?NextToken={token}"),
        Value::Null,
        target,
        200,
    );
    assert_eq!(second, json!({"Environments":["beta"]}));
}
