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

#[test]
fn cloudtrail_lists_summaries_and_describes_configuration() {
    use crate::{dispatch::Dispatcher, route::Index, table::Tables};
    use serde_json::{Value, json};

    let index = Index::new(vec![crate::load("cloudtrail").unwrap()]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["region".into(), "other".into()],
        default_principal: "caller",
    };
    let summary = json!({
        "Name": "sample",
        "HomeRegion": "region",
        "TrailARN": "arn:aws:cloudtrail:region:000000000000:trail/sample"
    });
    let mut trail = summary.clone();
    trail["S3BucketName"] = json!("sample-bucket");
    let stored = rows("cloudtrail", "trail", &[&trail.to_string()]);
    let send = |region: &str, op: &str, input: Value, status: u16| {
        let target = format!("com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101.{op}");
        let request = http::Request::post("/")
            .header("x-amz-target", target)
            .header("x-simulator-region", region)
            .header("content-type", "application/x-amz-json-1.1")
            .body(input.to_string().into_bytes())
            .unwrap();
        let reply = dispatcher.serve(
            &request,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &stored,
                account: "000000000000",
                now: time::OffsetDateTime::UNIX_EPOCH,
                entropy: &mut NoEntropy,
                policy: &mut Decisions::default(),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            reply.status(),
            status,
            "{op}: {}",
            String::from_utf8_lossy(reply.body())
        );
        serde_json::from_slice::<Value>(reply.body()).unwrap()
    };
    assert_eq!(
        send("other", "ListTrails", json!({}), 200),
        json!({"Trails":[]})
    );
    assert_eq!(
        send("other", "DescribeTrails", json!({}), 200),
        json!({"trailList":[]})
    );

    assert_eq!(
        send("region", "ListTrails", json!({}), 200),
        json!({"Trails":[summary]})
    );
    assert_eq!(
        send(
            "region",
            "DescribeTrails",
            json!({"includeShadowTrails":true}),
            200
        ),
        json!({"trailList":[trail]})
    );
    send(
        "region",
        "DescribeTrails",
        json!({"trailNameList":["sample"]}),
        400,
    );
}
