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
    regional_rows(service, kind, documents, "region")
}
fn regional_rows(service: &str, kind: &str, documents: &[&str], region: &str) -> Connection {
    let mut conn = db();
    let tx = conn.transaction().unwrap();
    for (i, doc) in documents.iter().enumerate() {
        let id = (i + 1).to_string();
        insert_row(
            &tx,
            &Row {
                service: service.into(),
                kind: kind.into(),
                region: region.into(),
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

mod metadata {
    //! Exercise the read routes against local rows without requiring create operations.
    use super::{Decisions, NoEntropy, Row, db, fields, insert_row};
    use crate::{dispatch::Dispatcher, route::Index, table::Tables};
    use http::Request;
    use rusqlite::Connection;
    use serde_json::{Value, json};

    fn seed(db: &mut Connection, service: &str, kind: &str, seq: i64, doc: &Value) {
        let name = doc["Name"].as_str().unwrap();
        let tx = db.transaction().unwrap();
        insert_row(
            &tx,
            &Row {
                service: service.into(),
                kind: kind.into(),
                region: "us-east-1".into(),
                id: doc["Id"].as_str().unwrap_or(name).into(),
                name: name.into(),
                arn: doc["Arn"]
                    .as_str()
                    .or_else(|| doc["TrailARN"].as_str())
                    .unwrap()
                    .into(),
                seq,
                document: fields(&doc.to_string()),
                ..Default::default()
            },
        )
        .unwrap();
        tx.commit().unwrap();
    }

    fn serve(index: &Index, db: &Connection, request: Request<Vec<u8>>, status: u16) -> Value {
        let dispatcher = Dispatcher {
            index,
            regions: &["us-east-1".into(), "us-west-2".into()],
            default_principal: "caller",
        };
        let reply = dispatcher.serve(
            &request,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db,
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
            "{request:?}: {}",
            String::from_utf8_lossy(reply.body())
        );
        serde_json::from_slice(reply.body()).unwrap()
    }

    #[test]
    fn cloudtrail_lists_summaries_and_describes_configuration() {
        let index = Index::new(vec![crate::load("cloudtrail").unwrap()]).unwrap();
        let summary = json!({
            "Name": "sample",
            "HomeRegion": "us-east-1",
            "TrailARN": "arn:aws:cloudtrail:us-east-1:000000000000:trail/sample"
        });
        let mut trail = summary.clone();
        trail["S3BucketName"] = json!("sample-bucket");

        let mut stored = db();
        seed(&mut stored, "cloudtrail", "trail", 1, &trail);
        let send = |region: &str, op: &str, input: Value, status: u16| {
            let target = format!("com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101.{op}");
            let request = http::Request::post("/")
                .header("x-amz-target", target)
                .header("x-simulator-region", region)
                .header("content-type", "application/x-amz-json-1.1")
                .body(input.to_string().into_bytes())
                .unwrap();

            serve(&index, &stored, request, status)
        };
        for identifier in [&summary["Name"], &summary["TrailARN"]] {
            let input = json!({"Name": identifier});
            assert_eq!(
                send("us-east-1", "GetTrail", input.clone(), 200),
                json!({"Trail":trail})
            );
            let absent = send("us-west-2", "GetTrail", input, 400);
            assert_eq!(absent["__type"], "TrailNotFoundException");
        }
        assert_eq!(
            send("us-west-2", "ListTrails", json!({}), 200),
            json!({"Trails":[]})
        );
        assert_eq!(
            send("us-west-2", "DescribeTrails", json!({}), 200),
            json!({"trailList":[]})
        );

        assert_eq!(
            send("us-east-1", "ListTrails", json!({}), 200),
            json!({"Trails":[summary]})
        );
        assert_eq!(
            send(
                "us-east-1",
                "DescribeTrails",
                json!({"includeShadowTrails":true}),
                200
            ),
            json!({"trailList":[trail]})
        );
        send(
            "us-east-1",
            "DescribeTrails",
            json!({"trailNameList":["sample"]}),
            400,
        );
    }

    #[test]
    fn wireless_profile_pages_and_details_are_scoped_by_kind_and_region() {
        let index = Index::new(vec![crate::load("iotwireless").unwrap()]).unwrap();
        let mut stored = db();
        // Reuse IDs across profile kinds so a lookup by ID alone cannot pass.
        let profiles = [
            (
                "deviceProfile",
                "/device-profiles",
                "DeviceProfile",
                json!({"MacVersion":"1.0.3"}),
            ),
            (
                "serviceProfile",
                "/service-profiles",
                "ServiceProfile",
                json!({"AddGwMetadata":true}),
            ),
        ];
        let summary = |resource: &str, id: i64| {
            json!({
                "Id": id.to_string(),
                "Name": format!("sample-{id}"),
                "Arn": format!("arn:aws:iotwireless:us-east-1:000000000000:{resource}/{id}")
            })
        };
        let mut seq = 0;
        for (kind, _, resource, settings) in &profiles {
            for id in 1..=2 {
                seq += 1;
                let mut doc = summary(resource, id);
                doc["LoRaWAN"] = settings.clone();
                seed(&mut stored, "iotwireless", kind, seq, &doc);
            }
        }
        let get = |region: &str, path: &str| {
            let request = Request::get(path)
                .header("x-simulator-service", "iotwireless")
                .header("x-simulator-region", region)
                .body(vec![])
                .unwrap();
            serve(&index, &stored, request, 200)
        };
        for (_, path, resource, settings) in profiles {
            let key = format!("{resource}List");
            assert_eq!(get("us-west-2", path), json!({&key:[]}));
            let mut first = get("us-east-1", &format!("{path}?maxResults=1"));
            let token = first.as_object_mut().unwrap().remove("NextToken").unwrap();
            let next = get(
                "us-east-1",
                &format!("{path}?nextToken={}", token.as_str().unwrap()),
            );
            for (id, page) in [(1, first), (2, next)] {
                let summary = summary(resource, id);
                assert_eq!(page, json!({&key:[summary]}));
                let mut detail = summary;
                detail["LoRaWAN"] = settings.clone();
                assert_eq!(get("us-east-1", &format!("{path}/{id}")), detail);
            }
        }
    }
}

fn inventory(db: &Connection, model: &str, target: &str, body: Value, status: u16) -> Value {
    let index =
        crate::route::Index::new(vec![crate::load(model).unwrap().with_service_checks()]).unwrap();
    let dispatcher = crate::dispatch::Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "caller",
    };
    let request = http::Request::post("/")
        .header("x-amz-target", target)
        .header("content-type", "application/x-amz-json-1.1")
        .body(body.to_string().into_bytes())
        .unwrap();
    let reply = dispatcher.serve(
        &request,
        "rid",
        &mut crate::table::Tables {
            rds: Default::default(),
            quota: None,
            objects: None,
            db,
            account: "000000000000",
            now: time::OffsetDateTime::UNIX_EPOCH,
            entropy: &mut NoEntropy,
            policy: &mut Decisions::default(),
            audit: &mut |_, _| {},
        },
    );
    assert_eq!(reply.status(), status, "{target}: {reply:?}");
    if reply.body().is_empty() {
        assert!(matches!(
            target,
            "CertificateManager.AddTagsToCertificate"
                | "CertificateManager.PutAccountConfiguration"
                | "CertificateManager.RemoveTagsFromCertificate"
                | "ACMPrivateCA.TagCertificateAuthority"
                | "ACMPrivateCA.UntagCertificateAuthority"
        ));
        Value::Null
    } else {
        serde_json::from_slice(reply.body()).unwrap()
    }
}

#[test]
fn certificate_summaries_filter_effective_status_and_refuse_incomplete_dns_metadata() {
    use serde_json::json;
    let conn = regional_rows(
        "acm",
        "certificate",
        &[
            r#"{"KeyAlgorithm":"RSA_2048","Status":"PENDING_VALIDATION",
                "CreatedAt":"1969-12-29T00:00:00Z","Options":{"Export":"DISABLED"}}"#,
            r#"{"KeyAlgorithm":"EC_prime256v1","Status":"ISSUED",
                "NotAfter":"1969-12-31T23:59:59Z","KeyUsages":[{"Name":"DIGITAL_SIGNATURE"}]}"#,
        ],
        "us-east-1",
    );
    let list = |body, status| {
        inventory(
            &conn,
            "acm",
            "CertificateManager.ListCertificates",
            body,
            status,
        )
    };
    let page = list(json!({}), 200);
    let items = page["CertificateSummaryList"].as_array().unwrap();
    assert_eq!(items.len(), 1);
    assert_eq!(items[0]["Status"], "VALIDATION_TIMED_OUT");
    assert_eq!(items[0]["ExportOption"], "DISABLED");
    let page = list(
        json!({"Includes":{"keyTypes":["EC_prime256v1"]},"CertificateStatuses":["EXPIRED"]}),
        200,
    );
    let item = &page["CertificateSummaryList"][0];
    assert_eq!(item["Status"], "EXPIRED");
    assert_eq!(item["KeyUsages"], json!(["DIGITAL_SIGNATURE"]));
    list(json!({"Includes":{"keyUsage":["DIGITAL_SIGNATURE"]}}), 400);
    list(json!({"MaxItems":0}), 400);
    let stored = read::list(&conn, "acm", "us-east-1", "certificate", "").unwrap();
    assert!(stored.iter().all(|row| matches!(
        &row.document["Status"],
        Raw::String(s) if s == "PENDING_VALIDATION" || s == "ISSUED"
    )));
    let pending = regional_rows(
        "acm",
        "certificate",
        &[r#"{"Status":"PENDING_VALIDATION",
            "DomainValidationOptions":[{"ValidationMethod":"DNS"}]}"#],
        "us-east-1",
    );
    inventory(
        &pending,
        "acm",
        "CertificateManager.ListCertificates",
        json!({}),
        501,
    );
}

#[test]
fn authority_inventory_keeps_owner_filter_and_only_expires_active_rows() {
    use serde_json::json;
    let conn = regional_rows(
        "acm-pca",
        "certificateAuthority",
        &[
            r#"{"ResourceOwner":"SELF","Status":"ACTIVE","NotAfter":"1969-12-31T23:59:59Z"}"#,
            r#"{"ResourceOwner":"SELF","Status":"ACTIVE","NotAfter":"1970-01-01T00:00:00Z"}"#,
            r#"{"ResourceOwner":"SELF","Status":"DISABLED","NotAfter":"1969-12-31T23:59:59Z"}"#,
        ],
        "us-east-1",
    );
    let list = |owner: &str| {
        inventory(
            &conn,
            "acm-pca",
            "ACMPrivateCA.ListCertificateAuthorities",
            json!({"ResourceOwner":owner}),
            200,
        )
    };
    inventory(
        &conn,
        "acm-pca",
        "ACMPrivateCA.ListCertificateAuthorities",
        json!({"MaxResults":0}),
        400,
    );
    assert_eq!(list("OTHER_ACCOUNTS")["CertificateAuthorities"], json!([]));
    let page = list("SELF");
    let items = page["CertificateAuthorities"].as_array().unwrap();
    assert_eq!(items.len(), 3);
    assert!(items.iter().any(|v| v["Status"] == "ACTIVE"));
    assert!(items.iter().any(|v| v["Status"] == "EXPIRED"));
    assert!(items.iter().any(|v| v["Status"] == "DISABLED"));
}

#[test]
fn pending_dns_inventory_reads_only_unmatched_local_records() {
    use serde_json::json;
    let conn = regional_rows(
        "acm",
        "certificate",
        &[
            r#"{"KeyAlgorithm":"RSA_2048","Status":"PENDING_VALIDATION","DomainName":"sub.example.test",
        "CreatedAt":"1969-12-31T12:00:00Z","DomainValidationOptions":[{"ValidationMethod":"DNS",
        "ValidationStatus":"PENDING_VALIDATION","ResourceRecord":{"Name":"_check.sub.example.test.",
        "Type":"CNAME","Value":"target.example.test."}}]}"#,
            r#"{"KeyAlgorithm":"RSA_2048","Status":"ISSUED","DomainName":"other.example.test"}"#,
        ],
        "us-east-1",
    );
    let list = |body, status| {
        inventory(
            &conn,
            "acm",
            "CertificateManager.ListCertificates",
            body,
            status,
        )
    };
    let before = read::list(&conn, "acm", "us-east-1", "certificate", "").unwrap();
    let page = list(json!({"MaxItems":1}), 200);
    assert_eq!(
        page["CertificateSummaryList"][0]["Status"],
        "PENDING_VALIDATION"
    );
    let next = page["NextToken"].as_str().unwrap();
    let rest = list(json!({"MaxItems":1,"NextToken":next}), 200);
    assert_eq!(rest["CertificateSummaryList"][0]["Status"], "ISSUED");
    let pending = json!({"CertificateStatuses":["PENDING_VALIDATION"]});
    let expected = list(pending.clone(), 200);
    assert_eq!(
        expected["CertificateSummaryList"].as_array().unwrap().len(),
        1
    );
    let zone = |id: &str, name: &str| {
        conn.execute(
            "INSERT INTO aws_route53_zones VALUES(?1,?2,?1,'')",
            [id, name],
        )
        .unwrap()
    };
    let record = |id: &str, value: &str| {
        let name = "_check.sub.example.test.";
        let doc = json!({"Name":name,"Type":"CNAME","TTL":60,"Values":[value]}).to_string();
        conn.execute(
            "INSERT INTO aws_route53_records VALUES(?,?,'CNAME',?)",
            [id, name, &doc],
        )
        .unwrap();
    };
    zone("parent", "example.test.");
    record("parent", "target.example.test.");
    list(json!({"CertificateStatuses":["ISSUED"]}), 501);
    zone("child", "sub.example.test.");
    assert_eq!(list(pending.clone(), 200), expected);
    record("child", "different.example.test.");
    assert_eq!(list(pending.clone(), 200), expected);
    zone("duplicate", "sub.example.test.");
    record("duplicate", "target.example.test.");
    assert_eq!(list(pending, 200), expected);
    let after = read::list(&conn, "acm", "us-east-1", "certificate", "").unwrap();
    assert_eq!(after[0].document, before[0].document);
}

#[test]
fn pending_dns_inventory_requires_no_validation_transition() {
    use serde_json::json;
    let proved = json!({"ValidationMethod":"DNS","ValidationStatus":"SUCCESS"});
    let pending = json!({"ValidationMethod":"DNS","ValidationStatus":"PENDING_VALIDATION",
        "ResourceRecord":{"Name":"_pending.example.test.","Type":"CNAME","Value":"target.example.test."}});
    for (domains, created, status, expected) in [
        (
            json!([proved, pending]),
            "1969-12-31T23:00:00Z",
            200,
            "PENDING_VALIDATION",
        ),
        (json!([proved]), "1969-12-31T23:00:00Z", 501, ""),
        (
            json!([proved, pending]),
            "1969-12-29T00:00:00Z",
            200,
            "VALIDATION_TIMED_OUT",
        ),
    ] {
        let document =
            json!({"Status":"PENDING_VALIDATION","KeyAlgorithm":"RSA_2048","CreatedAt":created,
            "DomainValidationOptions":domains})
            .to_string();
        let db = regional_rows("acm", "certificate", &[&document], "us-east-1");
        let page = inventory(
            &db,
            "acm",
            "CertificateManager.ListCertificates",
            json!({}),
            status,
        );
        if status == 200 {
            assert_eq!(page["CertificateSummaryList"][0]["Status"], expected);
        }
    }
}

fn scoped_inventory(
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
    let bots = scoped_inventory(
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
    scoped_inventory(&db, model, path, json!({}), bot, 403);
    let aliases = scoped_inventory(&db, model, path, json!({}), bot, 200);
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
    scoped_inventory(&db, "mwaa", "/environments", Value::Null, target, 403);
    let first = scoped_inventory(
        &db,
        "mwaa",
        "/environments?MaxResults=1",
        Value::Null,
        target,
        200,
    );
    assert_eq!(first["Environments"], json!(["alpha"]));
    let token = first["NextToken"].as_str().unwrap();
    let second = scoped_inventory(
        &db,
        "mwaa",
        &format!("/environments?NextToken={token}"),
        Value::Null,
        target,
        200,
    );
    assert_eq!(second, json!({"Environments":["beta"]}));
}

const CERT: &str =
    "arn:aws:acm:us-east-1:000000000000:certificate/12345678-1234-1234-1234-123456789abc";
const CA: &str = "arn:aws:acm-pca:us-east-1:000000000000:certificate-authority/12345678-1234-1234-1234-123456789abc";

fn metadata_row(arn: &str, mut document: Value) -> Connection {
    let (model, kind, member) = if arn == CA {
        ("acm-pca", "certificateAuthority", "Arn")
    } else {
        ("acm", "certificate", "CertificateArn")
    };
    document[member] = Value::String(arn.into());
    let mut conn = db();
    let tx = conn.transaction().unwrap();
    insert_row(
        &tx,
        &Row {
            service: model.into(),
            kind: kind.into(),
            region: "us-east-1".into(),
            arn: arn.into(),
            id: arn.rsplit('/').next().unwrap().into(),
            name: "sample".into(),
            seq: 1,
            document: fields(&document.to_string()),
            ..Default::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    conn
}

#[test]
fn metadata_describe_certificate() {
    use serde_json::json;
    let db = metadata_row(
        CERT,
        json!({"Status":"ISSUED","DomainName":"demo.example","Type":"PRIVATE","Exported":true,"RenewalEligibility":"INELIGIBLE","KeyUsages":[{"Name":"DIGITAL_SIGNATURE"}],"NotAfter":"1970-01-01T00:00:00Z"}),
    );
    let get = |arn: &str, status| {
        inventory(
            &db,
            "acm",
            "CertificateManager.DescribeCertificate",
            json!({"CertificateArn":arn}),
            status,
        )
    };
    let detail = &get(CERT, 200)["Certificate"];
    assert_eq!(detail["Status"], "ISSUED");
    assert_eq!(detail["RenewalEligibility"], "ELIGIBLE");
    assert_eq!(detail["KeyUsages"][0]["Name"], "DIGITAL_SIGNATURE");
    let missing = get(&CERT.replace("us-east-1", "us-west-2"), 400);
    assert_eq!(missing["__type"], "ResourceNotFoundException");
}

#[test]
fn metadata_describe_authority() {
    use serde_json::json;
    let db = metadata_row(
        CA,
        json!({"Status":"ACTIVE","Type":"ROOT","NotAfter":"1969-12-31T23:59:59Z"}),
    );
    let get = |arn: &str, status| {
        inventory(
            &db,
            "acm-pca",
            "ACMPrivateCA.DescribeCertificateAuthority",
            json!({"CertificateAuthorityArn":arn}),
            status,
        )
    };
    let detail = &get(CA, 200)["CertificateAuthority"];
    assert_eq!(detail["Status"], "EXPIRED");
    assert_eq!(detail["Arn"], CA);
    assert_eq!(
        read::find_arn(&db, "acm-pca", CA).unwrap().document["Status"],
        Raw::String("ACTIVE".into())
    );
    let missing = get(&CA.replace("us-east-1", "us-west-2"), 400);
    assert_eq!(missing["__type"], "ResourceNotFoundException");
}

fn tag_cycle(arn: &str, model: &str, prefix: &str, member: &str, ops: [&str; 3]) {
    use serde_json::json;
    let db = metadata_row(arn, json!({"Status":"EXPIRED"}));
    let [add, list, remove] = ops;
    let send = |op: &str, tags: Value| {
        let mut body = json!({(member):arn});
        if !tags.is_null() {
            body["Tags"] = tags;
        }
        inventory(&db, model, &format!("{prefix}.{op}"), body, 200)
    };
    let row = || read::find_arn(&db, model, arn).unwrap();
    let original = row();
    send(
        add,
        json!([{"Key":"team","Value":"red"},{"Key":"keep","Value":"blue"}]),
    );
    send(add, json!([{"Key":"team","Value":"green"}]));
    let saved = row();
    assert_eq!(
        send(list, Value::Null)["Tags"],
        json!([{"Key":"keep","Value":"blue"},{"Key":"team","Value":"green"}])
    );
    send(
        remove,
        json!([{"Key":"team","Value":"red"},{"Key":"keep","Value":""},{"Key":"missing"}]),
    );
    inventory(
        &db,
        model,
        &format!("{prefix}.{remove}"),
        json!({(member):arn.replace("us-east-1","us-west-2"),"Tags":[{"Key":"keep"}]}),
        400,
    );
    assert_eq!(row(), saved);
    send(
        remove,
        json!([{"Key":"team","Value":"green"},{"Key":"keep"}]),
    );
    assert_eq!(send(list, Value::Null)["Tags"], json!([]));
    send(add, json!([{"Key":"empty","Value":""}]));
    send(remove, json!([{"Key":"empty","Value":""}]));
    assert!(row().tags.is_empty());
    assert_eq!(row().document, original.document);
}

#[test]
fn metadata_certificate_tags() {
    tag_cycle(
        CERT,
        "acm",
        "CertificateManager",
        "CertificateArn",
        [
            "AddTagsToCertificate",
            "ListTagsForCertificate",
            "RemoveTagsFromCertificate",
        ],
    );
}

#[test]
fn metadata_authority_tags() {
    tag_cycle(
        CA,
        "acm-pca",
        "ACMPrivateCA",
        "CertificateAuthorityArn",
        [
            "TagCertificateAuthority",
            "ListTags",
            "UntagCertificateAuthority",
        ],
    );
}

#[test]
fn metadata_validation_timeout_is_a_read_only_view() {
    use serde_json::json;
    let doc = json!({"Status":"PENDING_VALIDATION","CreatedAt":"1969-12-29T00:00:00Z",
    "DomainValidationOptions":[
        {"DomainName":"one.example","ValidationMethod":"DNS","ValidationStatus":"SUCCESS"},
        {"DomainName":"two.example","ValidationMethod":"DNS","ValidationStatus":"PENDING_VALIDATION"}
    ]});
    let db = metadata_row(CERT, doc.clone());
    let before = read::find_arn(&db, "acm", CERT).unwrap();
    let get = |conn: &Connection, status| {
        inventory(
            conn,
            "acm",
            "CertificateManager.DescribeCertificate",
            json!({"CertificateArn":CERT}),
            status,
        )
    };
    let detail = &get(&db, 200)["Certificate"];
    assert_eq!(detail["Status"], "VALIDATION_TIMED_OUT");
    let domains = &detail["DomainValidationOptions"];
    assert_eq!(domains[0]["ValidationStatus"], "SUCCESS");
    assert_eq!(domains[1]["ValidationStatus"], "FAILED");
    assert_eq!(read::find_arn(&db, "acm", CERT).unwrap(), before);
    let mut pending = doc;
    pending["CreatedAt"] = json!("1969-12-31T12:00:00Z");
    // Incomplete DNS metadata must still refuse the read before timeout.
    get(&metadata_row(CERT, pending), 501);
}

#[test]
fn acm_expiry_default_and_regional_replacement() {
    use serde_json::json;
    let conn = db();
    let get = || {
        inventory(
            &conn,
            "acm",
            "CertificateManager.GetAccountConfiguration",
            json!({}),
            200,
        )
    };
    let put = |body, status| {
        inventory(
            &conn,
            "acm",
            "CertificateManager.PutAccountConfiguration",
            body,
            status,
        )
    };
    let rows = || read::list(&conn, "acm", "us-east-1", "accountConfiguration", "").unwrap();
    assert_eq!(get(), json!({"ExpiryEvents":{"DaysBeforeExpiry":45}}));
    assert!(rows().is_empty());
    put(json!({"ExpiryEvents":{"DaysBeforeExpiry":10}}), 400);
    assert!(rows().is_empty());
    for days in [10, 1, 32] {
        let events = json!({"DaysBeforeExpiry":days});
        put(
            json!({"IdempotencyToken":"same","ExpiryEvents":events}),
            200,
        );
        assert_eq!(get(), json!({"ExpiryEvents":events}));
        let stored = rows();
        assert_eq!(stored.len(), 1);
        assert_eq!(stored[0].id, "default");
        assert_eq!(
            stored[0].arn,
            "arn:aws:acm:us-east-1:000000000000:account-configuration"
        );
        assert!(!stored[0].document.contains_key("IdempotencyToken"));
    }
    let before = rows();
    put(
        json!({"IdempotencyToken":"same","ExpiryEvents":{"DaysBeforeExpiry":0}}),
        400,
    );
    assert_eq!(rows(), before);
    put(json!({"IdempotencyToken":"same"}), 200);
    assert_eq!(get(), json!({"ExpiryEvents":{"DaysBeforeExpiry":32}}));
    put(json!({"IdempotencyToken":"same","ExpiryEvents":{}}), 200);
    assert_eq!(get(), json!({"ExpiryEvents":{}}));
}

#[test]
fn acm_expiry_updates_saved_settings_without_touching_certificate() {
    use serde_json::json;
    let mut conn = metadata_row(
        CERT,
        json!({"Status":"EXPIRED","DomainName":"demo.example"}),
    );
    let cert = read::find_arn(&conn, "acm", CERT).unwrap();
    let tx = conn.transaction().unwrap();
    for (seq, region, days) in [(2, "us-east-1", 12), (3, "us-west-2", 17)] {
        insert_row(
            &tx,
            &Row {
                service: "acm".into(),
                kind: "accountConfiguration".into(),
                id: "default".into(),
                name: "default".into(),
                region: region.into(),
                seq,
                arn: format!("arn:aws:acm:{region}:000000000000:account-configuration"),
                document: fields(&json!({"ExpiryEvents":{"DaysBeforeExpiry":days}}).to_string()),
                ..Default::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    let other = || read::list(&conn, "acm", "us-west-2", "accountConfiguration", "").unwrap();
    let before = other();
    let get = || {
        inventory(
            &conn,
            "acm",
            "CertificateManager.GetAccountConfiguration",
            json!({}),
            200,
        )
    };
    assert_eq!(get()["ExpiryEvents"]["DaysBeforeExpiry"], 12);
    inventory(
        &conn,
        "acm",
        "CertificateManager.PutAccountConfiguration",
        json!({"IdempotencyToken":"update","ExpiryEvents":{"DaysBeforeExpiry":9}}),
        200,
    );
    assert_eq!(get()["ExpiryEvents"]["DaysBeforeExpiry"], 9);
    assert_eq!(other(), before);
    assert_eq!(read::find_arn(&conn, "acm", CERT).unwrap(), cert);
}

#[test]
fn acm_expiry_first_put_uses_generated_default_when_omitted() {
    use serde_json::json;
    let conn = db();
    inventory(
        &conn,
        "acm",
        "CertificateManager.PutAccountConfiguration",
        json!({"IdempotencyToken":"initial"}),
        200,
    );
    let stored = read::list(&conn, "acm", "us-east-1", "accountConfiguration", "").unwrap();
    assert_eq!(stored.len(), 1);
    assert_eq!(
        inventory(
            &conn,
            "acm",
            "CertificateManager.GetAccountConfiguration",
            json!({}),
            200
        ),
        json!({"ExpiryEvents":{"DaysBeforeExpiry":45}})
    );
}
