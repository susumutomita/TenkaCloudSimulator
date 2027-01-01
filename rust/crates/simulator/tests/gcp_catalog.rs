#![cfg(all(feature = "gcp-catalog", not(target_family = "wasm")))]
use http::{Request, header};
use serde_json::Value;
use std::time::Duration;
use tenka_sim_core::{Host, Task};
use tenka_simulator::{NativeHost, Simulator, schema};

struct Fixed(NativeHost);
impl Host for Fixed {
    fn unix_millis(&self) -> i64 {
        1_793_966_400_000
    }
    fn elapsed(&self) -> Duration {
        self.0.elapsed()
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        self.0.random(bytes)
    }
    fn sleep(&self, d: Duration) -> Task {
        self.0.sleep(d)
    }
    fn spawn(&self, t: Task) {
        self.0.spawn(t)
    }
    fn log(&self, message: &str) {
        self.0.log(message)
    }
}

#[test]
fn catalog_replays_pinned_go_steps_through_provider_after_reopen() {
    let dir = tempfile::tempdir().unwrap();
    let steps: Vec<Value> =
        serde_json::from_str(include_str!("../../../generated/gcp-catalog/steps.json")).unwrap();
    assert_eq!(steps.len(), 7);
    for step in steps {
        let host = Fixed(NativeHost::default());
        let db = schema::open(&dir.path().join("catalog.db"), &Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let request = &step["Request"];
        let r = Request::builder()
            .method(request["Method"].as_str().unwrap())
            .uri(format!(
                "/_simulator/providers/gcp{}",
                request["Path"].as_str().unwrap()
            ))
            .header(header::HOST, "127.0.0.1:9000")
            .header(header::CONTENT_TYPE, "application/json")
            .body(if request["Body"].is_null() {
                vec![]
            } else {
                serde_json::to_vec(&request["Body"]).unwrap()
            })
            .unwrap();
        let res = sim.handle(r);
        let body: Value = serde_json::from_slice(res.body()).unwrap();
        assert_eq!(
            u64::from(res.status().as_u16()),
            step["Status"].as_u64().unwrap(),
            "{body}"
        );
        assert_eq!(body, step["Response"]);
        let caps = sim.handle(
            Request::get("/_simulator/v1/capabilities")
                .header(header::HOST, "127.0.0.1:9000")
                .body(vec![])
                .unwrap(),
        );
        let value: Value = serde_json::from_slice(caps.body()).unwrap();
        let apis = value["gcpCatalog"]["apis"].as_array().unwrap();
        assert_eq!(apis.len(), 43);
        let methods: u64 = apis.iter().map(|a| a["methods"].as_u64().unwrap()).sum();
        assert_eq!(methods, 790);
    }
}

#[test]
fn biglake_catalog_metadata_is_scoped_to_location() {
    let dir = tempfile::tempdir().unwrap();
    let call = |method: &str, path: &str| {
        let host = Fixed(NativeHost::default());
        let db = schema::open(&dir.path().join("lake.db"), &Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let req = Request::builder()
            .method(method)
            .uri(path)
            .header(header::HOST, "127.0.0.1:9000")
            .header(header::CONTENT_TYPE, "application/json")
            .body(if method == "POST" {
                b"{}".to_vec()
            } else {
                vec![]
            })
            .unwrap();
        let res = sim.handle(req);
        assert_eq!(
            res.status(),
            200,
            "{path}: {}",
            String::from_utf8_lossy(res.body())
        );
        serde_json::from_slice::<Value>(res.body()).unwrap()
    };
    let caps = call("GET", "/_simulator/v1/capabilities");
    let api = caps["gcpCatalog"]["apis"]
        .as_array()
        .unwrap()
        .iter()
        .find(|a| a["name"] == "biglake")
        .unwrap();
    assert_eq!(api["methods"], 14);
    for location in ["us-central1", "us-east1"] {
        let parent = format!("projects/tenkacloud-local/locations/{location}/catalogs");
        let path = format!("/_simulator/providers/gcp/biglake/v1/{parent}");
        assert_eq!(call("GET", &path), serde_json::json!({"catalogs":[]}));
        let expected = serde_json::json!({"name":format!("{parent}/sales_catalog"),"createTime":"2026-11-06T12:00:00Z","updateTime":"2026-11-06T12:00:00Z"});
        assert_eq!(
            call("POST", &format!("{path}?catalogId=sales_catalog")),
            expected
        );
        assert_eq!(call("GET", &format!("{path}/sales_catalog")), expected);
        assert_eq!(
            call("GET", &path),
            serde_json::json!({"catalogs":[expected]})
        );
    }
}

#[test]
fn dataplex_nested_metadata_and_completed_operations_survive_reopen() {
    let dir = tempfile::tempdir().unwrap();
    let call = |method: &str, path: &str, body: &str| {
        let host = Fixed(NativeHost::default());
        let db = schema::open(&dir.path().join("dataplex.db"), &Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let request = Request::builder()
            .method(method)
            .uri(format!("/_simulator/providers/gcp/dataplex/v1/projects/tenkacloud-local/locations/us-central1/{path}"))
            .header(header::HOST, "127.0.0.1:9000")
            .header(header::CONTENT_TYPE, "application/json")
            .body(body.as_bytes().to_vec()).unwrap();
        let res = sim.handle(request);
        let value: Value = serde_json::from_slice(res.body()).unwrap();
        assert_eq!(res.status(), 200, "{path} {value}");
        value
    };
    let preview = call("POST", "lakes?lakeId=sales&validateOnly=true", "{}");
    assert_eq!(preview["done"], true);
    assert_eq!(
        call("GET", "operations", ""),
        serde_json::json!({"operations":[]})
    );
    assert_eq!(call("GET", "lakes", ""), serde_json::json!({"lakes":[]}));
    let lake = call("POST", "lakes?lakeId=sales", "{}");
    let zone = call(
        "POST",
        "lakes/sales/zones?zoneId=raw",
        r#"{"type":"RAW","resourceSpec":{"locationType":"SINGLE_REGION"},"discoverySpec":{"enabled":false}}"#,
    );
    let resource = call("GET", "lakes/sales/zones/raw", "");
    assert_eq!(resource["state"], "ACTIVE");
    assert_eq!(resource["uid"], zone["response"]["uid"]);
    let first = call("GET", "operations?pageSize=1", "");
    assert_eq!(first["operations"], serde_json::json!([lake]));
    let token = first["nextPageToken"].as_str().unwrap();
    let last = call(
        "GET",
        &format!("operations?pageSize=1&pageToken={token}"),
        "",
    );
    assert_eq!(last, serde_json::json!({"operations":[zone]}));
    let id = zone["name"].as_str().unwrap().rsplit('/').next().unwrap();
    assert_eq!(call("GET", &format!("operations/{id}"), ""), zone);
}
