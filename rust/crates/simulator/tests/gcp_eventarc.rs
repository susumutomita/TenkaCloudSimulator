#![cfg(all(feature = "gcp-eventarc", not(target_family = "wasm")))]
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

#[test]
fn eventarc_catalog() {
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
    let read = |url: &str, status: u16| {
        let r = Request::get(url)
            .header(header::HOST, "127.0.0.1:9000")
            .body(vec![])
            .unwrap();
        let res = sim.handle(r);
        assert_eq!(res.status(), status, "{res:?}");
        serde_json::from_slice::<Value>(res.body()).unwrap()
    };
    let get = |url: &str| read(url, 200);
    let caps = get("/_simulator/v1/capabilities");
    let base = "/_simulator/providers/gcp/eventarc/v1/projects/tenkacloud-local/locations";
    let methods = &caps["gcpEventarc"]["methods"];
    let first = get(&format!("{base}?pageSize=2"));
    let token = first["nextPageToken"].as_str().unwrap();
    let rest = get(&format!("{base}?pageToken={token}"));
    let rows = first["locations"]
        .as_array()
        .unwrap()
        .iter()
        .chain(rest["locations"].as_array().unwrap())
        .collect::<Vec<_>>();
    assert_eq!(first["locations"].as_array().unwrap().len(), 2);
    assert_eq!(get(base)["locations"], json!(rows));
    assert_eq!(
        read(&format!("{base}?pageSize=-1"), 400)["error"]["status"],
        "INVALID_ARGUMENT"
    );

    assert_eq!(
        methods,
        &json!([
            "projects.locations.get",
            "projects.locations.list",
            "projects.locations.providers.get",
            "projects.locations.providers.list"
        ])
    );
    assert_eq!(rows.len(), 7);
    for (row, id) in rows.iter().zip([
        "asia-northeast1",
        "eu",
        "europe-west1",
        "us",
        "us-central1",
        "us-east1",
        "us-west1",
    ]) {
        assert_eq!(row["locationId"], id);
        assert_eq!(get(&format!("{base}/{id}")), **row);
        let url = format!("{base}/{id}/providers");
        let item = get(&format!("{url}/storage.googleapis.com"));
        assert_eq!(
            item["name"],
            format!("projects/tenkacloud-local/locations/{id}/providers/storage.googleapis.com")
        );
        assert_eq!(item["displayName"], "Cloud Storage");
        assert_eq!(
            get(&format!("{url}?pageSize=1")),
            json!({"providers":[item]})
        );
        let events = item["eventTypes"].as_array().unwrap();
        assert_eq!(events.len(), 3);
        for (event, kind) in events
            .iter()
            .zip(["finalized", "deleted", "metadataUpdated"])
        {
            assert_eq!(
                event["type"],
                format!("google.cloud.storage.object.v1.{kind}")
            );
            assert_eq!(event["filteringAttributes"][1]["attribute"], "bucket");
            assert_eq!(event["filteringAttributes"][1]["required"], true);
        }
    }
    let err = read(&format!("{base}/us/providers/unknown"), 404);
    assert_eq!(err["error"]["status"], "NOT_FOUND");
    assert_eq!(
        err["error"]["message"],
        r#"The simulator has no provider "unknown". The catalog lists storage.googleapis.com."#
    );
}
