#![cfg(all(feature = "gcp-telcoautomation", not(target_family = "wasm")))]
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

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
