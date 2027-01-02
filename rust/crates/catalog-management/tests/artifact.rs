use http::Request;
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::Operator,
    authorize::Policy,
    dispatch::Dispatcher,
    generate::Entropy,
    load,
    rds::Runtime,
    route::Index,
    table::{Tables, supported},
    value::Failure,
};
use tenka_sim_catalog_management::hooks;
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
const LIST: &str = "/v1/report/list";
const DETAIL: &str = "/v1/report/getMetadata?reportId=report-AAAAAAAAAAAAAAAA";
const HELD: &str = "arn:aws:artifact:us-east-1::report/report-AAAAAAAAAAAAAAAA:3";
const ANY: &str = "arn:aws:artifact:us-east-1::report/report-AAAAAAAAAAAAAAAA:*";

#[test]
fn report_inventory_and_versions_follow_the_operator_fixture() {
    let db = Connection::open_in_memory().unwrap();
    let service = load("artifact")
        .unwrap()
        .with_service_checks()
        .attach(hooks("artifact"))
        .unwrap();
    for op in ["GetReport", "GetTermForReport", "ListCustomerAgreements"] {
        assert!(!supported(&service, op));
    }
    let index = Index::new(vec![service]).unwrap();
    let get = |file: Option<&Value>, path: &str, resource: &str, status: u16| {
        let mut operator = Operator::default();
        if let Some(file) = file {
            operator
                .files
                .insert("artifact-documents-file", serde_json::to_vec(file).unwrap());
        }
        let request = Request::get(path)
            .header("x-simulator-service", "artifact")
            .body(vec![])
            .unwrap();
        let d = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "user",
        };
        let reply = d.serve(
            &request,
            "rid",
            &mut Tables {
                rds: Runtime {
                    operator: Some(&operator),
                    ..Default::default()
                },
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut Fixed,
                policy: &mut Caller(resource),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            reply.status(),
            status,
            "{path} {}",
            String::from_utf8_lossy(reply.body())
        );
        serde_json::from_slice::<Value>(reply.body()).unwrap()
    };
    assert_eq!(get(None, LIST, "*", 200)["reports"], json!([]));
    get(None, DETAIL, ANY, 404);
    get(None, DETAIL, HELD, 403);
    let file = json!({"reports":[
       {"id":"report-AAAAAAAAAAAAAAAA","version":3,"category":"Training","termArn":"arn:aws:artifact:::term/sample","periodStart":"2026-01-01T00:00:00.250Z","createdAt":"2026-01-01T00:00:00Z"},
       {"id":"report-BBBBBBBBBBBBBBBB","version":2}
    ]});
    let data = Some(&file);
    let mut duplicate = file.clone();
    duplicate["reports"][1]["id"] = json!("report-AAAAAAAAAAAAAAAA");
    get(Some(&duplicate), LIST, "*", 500);
    let mut invalid_time = file.clone();
    invalid_time["reports"][1]["periodEnd"] = json!("2026-01-02T00:00:00.000001Z");
    get(Some(&invalid_time), LIST, "*", 500);
    get(data, LIST, HELD, 403);
    let first = get(data, &format!("{LIST}?maxResults=1"), "*", 200);
    assert_eq!(first["reports"][0]["arn"], HELD);
    assert_eq!(first["reports"][0]["state"], "PUBLISHED");
    assert!(first["reports"][0].get("createdAt").is_none());
    let token = first["nextToken"].as_str().unwrap();
    let next = format!("{LIST}?nextToken={token}");
    let last = get(data, &next, "*", 200);
    assert_eq!(last["reports"][0]["id"], "report-BBBBBBBBBBBBBBBB");
    assert!(last.get("nextToken").is_none());
    let mut changed = file.clone();
    changed["reports"][1]["version"] = json!(4);
    get(Some(&changed), &next, "*", 400);
    get(data, DETAIL, ANY, 404);
    get(data, DETAIL, "other", 403);
    get(
        data,
        &format!("{DETAIL}&reportVersion=2"),
        &HELD.replace(":3", ":2"),
        404,
    );
    get(data, &format!("{DETAIL}&reportVersion=3"), ANY, 403);
    let detail = get(data, DETAIL, HELD, 200);
    assert_eq!(detail["reportDetails"]["version"], 3);
    assert_eq!(detail["reportDetails"]["category"], "Training");
    assert_eq!(
        detail["reportDetails"]["termArn"],
        "arn:aws:artifact:::term/sample"
    );
    assert!(first["reports"][0].get("termArn").is_none());
    assert_eq!(
        detail["reportDetails"]["periodStart"],
        "2026-01-01T00:00:00.250Z"
    );
    assert_eq!(
        detail,
        get(data, &format!("{DETAIL}&reportVersion=3"), HELD, 200)
    );
}
