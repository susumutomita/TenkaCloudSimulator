#![cfg(all(feature = "gcp-cloudscheduler", not(target_family = "wasm")))]
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

#[test]
fn scheduler_inventory_matches_the_go_pages_and_location_records() {
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
    let get = |url: &str| {
        let r = Request::get(url)
            .header(header::HOST, "127.0.0.1:9000")
            .body(vec![])
            .unwrap();
        let res = sim.handle(r);
        assert_eq!(res.status(), 200);
        serde_json::from_slice::<Value>(res.body()).unwrap()
    };
    let caps = get("/_simulator/v1/capabilities");
    assert_eq!(
        caps["gcpCloudScheduler"]["methods"],
        json!(["projects.locations.get", "projects.locations.list"])
    );
    let base = "/_simulator/providers/gcp/cloudscheduler/v1/projects/tenkacloud-local/locations";
    let ids = [
        "asia-northeast1",
        "europe-west1",
        "us-central1",
        "us-east1",
        "us-west1",
    ];
    let rows=ids.map(|id|json!({"locationId":id,"name":format!("projects/tenkacloud-local/locations/{id}"),"labels":{"cloud.googleapis.com/region":id}}));
    for (id, row) in ids.iter().zip(&rows) {
        assert_eq!(&get(&format!("{base}/{id}")), row);
    }
    for query in [
        "",
        "?pageSize=0",
        "?pageSize=501",
        "?%24alt=json%3Benum-encoding%3Dint",
    ] {
        assert_eq!(get(&format!("{base}{query}")), json!({"locations":rows}));
    }
    let first = "bG9jYXRpb25zCmV1cm9wZS13ZXN0MQ";
    let second = "bG9jYXRpb25zCnVzLWVhc3Qx";
    assert_eq!(
        get(&format!("{base}?pageSize=2")),
        json!({"locations":rows[..2],"nextPageToken":first})
    );
    assert_eq!(
        get(&format!("{base}?pageSize=2&pageToken={first}")),
        json!({"locations":rows[2..4],"nextPageToken":second})
    );
    assert_eq!(
        get(&format!("{base}?pageSize=2&pageToken={second}")),
        json!({"locations":rows[4..]})
    );
}
