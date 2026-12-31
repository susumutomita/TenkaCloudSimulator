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
        assert_eq!(value["gcpCatalog"]["apis"][0]["methods"], 5);
    }
}
