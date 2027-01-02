#![cfg(all(feature = "gcp-telcoautomation", not(target_family = "wasm")))]
//! The review of a blueprint, each step after a new start.
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

const LOCATION: &str = "projects/tenkacloud-local/locations/us-central1";
const API: &str = "/_simulator/providers/gcp/telcoautomation/v1";

struct Team(tempfile::TempDir);

impl Team {
    fn send(&self, enabled: bool, method: &str, url: &str, body: Value) -> (u16, Value) {
        let host = NativeHost::default();
        let options = schema::Options {
            telco_automation: enabled,
            ..Default::default()
        };
        let db = schema::open(&self.0.path().join("telco.db"), &options, &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let reply = sim.handle(
            Request::builder()
                .method(method)
                .uri(url)
                .header(header::HOST, "127.0.0.1:9000")
                .header(header::CONTENT_TYPE, "application/json")
                .body(if body.is_null() {
                    vec![]
                } else {
                    body.to_string().into_bytes()
                })
                .unwrap(),
        );
        let value = serde_json::from_slice(reply.body()).unwrap();
        (reply.status().as_u16(), value)
    }
    /// A call on the blueprint training, or on the list before it.
    fn call(&self, method: &str, rest: &str, body: Value) -> (u16, Value) {
        let url = format!("{API}/{LOCATION}/orchestrationClusters/lab/blueprints{rest}");
        self.send(true, method, &url, body)
    }
    fn ok(&self, method: &str, rest: &str, body: Value) -> Value {
        let (status, value) = self.call(method, rest, body);
        assert_eq!(status, 200, "{method} {rest}: {value}");
        value
    }
}

#[test]
fn an_approved_revision_stays_when_the_blueprint_goes_on() {
    let team = Team(tempfile::tempdir().unwrap());
    let library = format!("{API}/{LOCATION}/publicBlueprints/local-example");
    for enabled in [false, true, false] {
        let caps = team.send(enabled, "GET", "/_simulator/v1/capabilities", Value::Null);
        assert_eq!(caps.1["gcpTelcoAutomation"].is_object(), enabled);
        let status = team.send(enabled, "GET", &library, Value::Null).0;
        assert_eq!(status, if enabled { 200 } else { 501 });
    }

    let content = |text: &str| json!([{"path": "config.yaml", "content": text}]);
    assert_eq!(team.call("GET", "/training", Value::Null).0, 404);
    let made = team.ok(
        "POST",
        "?blueprintId=training",
        json!({"sourceBlueprint": "local-example", "files": content("zone: north\n")}),
    );
    assert_eq!(made["approvalState"], "DRAFT");
    assert_eq!(team.call("POST", "/training:approve", json!({})).0, 400);
    team.ok("POST", "/training:propose", json!({}));
    let rejected = team.ok("POST", "/training:reject", json!({}));
    assert_eq!(rejected["approvalState"], "DRAFT");
    assert_eq!(
        team.ok("GET", "/training", Value::Null)["approvalState"],
        "DRAFT"
    );
    team.ok("POST", "/training:propose", json!({}));
    let change = json!({"files": content("zone: south\n")});
    let edit = "/training?updateMask=files";
    let (status, refused) = team.call("PATCH", edit, change.clone());
    assert_eq!(
        (status, &refused["error"]["status"]),
        (400, &json!("FAILED_PRECONDITION"))
    );
    let approved = team.ok("POST", "/training:approve", json!({}));
    assert_eq!(approved["revisionId"], "1");

    let draft = team.ok("PATCH", edit, change);
    assert_eq!(
        (&draft["approvalState"], &draft["revisionId"]),
        (&json!("DRAFT"), &Value::Null)
    );
    let text = |id: &str| {
        team.ok(
            "GET",
            &format!("/{id}?view=BLUEPRINT_VIEW_FULL"),
            Value::Null,
        )["files"][0]["content"]
            .clone()
    };
    assert_eq!(text("training"), "zone: south\n");
    assert_eq!(text("training@1"), "zone: north\n");
    let drafts = team.ok("GET", "?filter=state=DRAFT", Value::Null);
    assert_eq!(drafts["blueprints"][0]["name"], draft["name"]);
    let history = team.ok("GET", "/training:listRevisions", Value::Null);
    assert_eq!(history["blueprints"].as_array().unwrap().len(), 1);

    team.ok("DELETE", "/training", Value::Null);
    assert_eq!(team.call("GET", "/training@1", Value::Null).0, 404);
}

#[test]
fn public_library_follows_the_current_startup_option_across_reopens() {
    let dir = tempfile::tempdir().unwrap();
    for enabled in [false, true, false, true] {
        let host = NativeHost::default();
        let db = schema::open(
            &dir.path().join("telco.db"),
            &schema::Options {
                telco_automation: enabled,
                ..Default::default()
            },
            &host,
        )
        .unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let get = |url: &str| {
            let r = Request::get(url)
                .header(header::HOST, "127.0.0.1:9000")
                .body(vec![])
                .unwrap();
            let res = sim.handle(r);
            (
                res.status().as_u16(),
                serde_json::from_slice::<Value>(res.body()).unwrap(),
            )
        };
        let (_, caps) = get("/_simulator/v1/capabilities");
        assert_eq!(caps.get("gcpTelcoAutomation").is_some(), enabled);
        for region in ["us-central1", "europe-west1"] {
            let parent = format!("projects/tenkacloud-local/locations/{region}/publicBlueprints");
            let url = format!("/_simulator/providers/gcp/telcoautomation/v1/{parent}");
            if !enabled {
                assert_eq!(get(&url).0, 501);
                continue;
            }
            let row = json!({"name":format!("{parent}/local-example"),"displayName":"Local example",
 "description":"An editable ConfigMap for local review. No deployment target.","sourceProvider":"TenkaCloud Simulator"});
            for query in [
                "",
                "?pageSize=0",
                "?pageSize=1",
                "?pageSize=101",
                "?%24alt=json%3Benum-encoding%3Dint",
            ] {
                assert_eq!(
                    get(&format!("{url}{query}")),
                    (200, json!({"publicBlueprints":[row]}))
                );
            }
            assert_eq!(get(&format!("{url}/local%2Dexample")), (200, row));
            assert_eq!(
                get(&format!("{url}/missing")),
                (
                    404,
                    json!({"error":{"code":404,"status":"NOT_FOUND","message":"Public blueprint not found."}})
                )
            );
        }
    }
}
