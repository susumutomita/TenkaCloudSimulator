#![cfg(all(feature = "gcp-appengine", not(target_family = "wasm")))]
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

#[test]
fn locations_match_the_go_inventory_without_creating_an_application() {
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
    let get = |path: &str, expected: u16| {
        let req = Request::get(path)
            .header(header::HOST, "127.0.0.1:9000")
            .body(vec![])
            .unwrap();
        let res = sim.handle(req);
        assert_eq!(res.status().as_u16(), expected);
        serde_json::from_slice::<Value>(res.body()).unwrap()
    };
    let caps = get("/_simulator/v1/capabilities", 200);
    assert_eq!(
        caps["gcpAppEngine"]["methods"],
        json!(["apps.locations.get", "apps.locations.list"])
    );
    let base = "/_simulator/providers/gcp/appengine/v1/apps/tenkacloud-local/locations";
    let inventory = [
        ("asia-northeast1", "asia-northeast1", "Tokyo"),
        ("europe-west", "europe-west1", "Belgium"),
        ("us-central", "us-central1", "Iowa"),
        ("us-east1", "us-east1", "South Carolina"),
    ];
    let rows=inventory.map(|(id,region,display)|{
 let expected=json!({
 "name":format!("apps/tenkacloud-local/locations/{id}"),"locationId":id,"displayName":display,
 "labels":{"cloud.googleapis.com/region":region},
 "metadata":{"@type":"type.googleapis.com/google.appengine.v1.LocationMetadata",
 "standardEnvironmentAvailable":true,"flexibleEnvironmentAvailable":false,"searchApiAvailable":false}});
 assert_eq!(get(&format!("{base}/{id}"),200),expected);
 expected
 });
    for query in [
        "",
        "?pageSize=0",
        "?pageSize=1001",
        "?alt=json&prettyPrint=false",
    ] {
        assert_eq!(
            get(&format!("{base}{query}"), 200),
            json!({"locations":rows})
        );
    }
    let token = "dXMtY2VudHJhbA";
    assert_eq!(
        get(&format!("{base}?pageSize=3"), 200),
        json!({"locations":rows[..3],"nextPageToken":token})
    );
    assert_eq!(
        get(&format!("{base}?pageSize=3&pageToken={token}"), 200),
        json!({"locations":rows[3..]})
    );
    assert_eq!(get(&format!("{base}/us%2Dcentral"), 200), rows[2]);
    assert_eq!(
        get(&format!("{base}/us-west9"), 404)["error"]["status"],
        "NOT_FOUND"
    );
}
