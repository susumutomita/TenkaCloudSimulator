#![cfg(all(feature = "gcp-cloudfunctions", not(target_family = "wasm")))]
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

#[test]
fn cloudfunctions_catalog() {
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
    let base = "/_simulator/providers/gcp/cloudfunctions/v2/projects/tenkacloud-local/locations";
    let methods = &caps["gcpCloudFunctions"]["methods"];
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
            "projects.locations.list",
            "projects.locations.runtimes.list"
        ])
    );
    assert_eq!(rows.len(), 5);
    for (row, id) in rows.iter().zip([
        "asia-northeast1",
        "europe-west1",
        "us-central1",
        "us-east1",
        "us-west1",
    ]) {
        assert_eq!(row["locationId"], id);
        assert_eq!(
            get(&format!("{base}/{id}/runtimes")),
            json!({"runtimes":[{
            "name":"python312","displayName":"Python 3.12","stage":"GA","environment":"GEN_2",
            "deprecationDate":{"year":2028,"month":10,"day":2},
            "decommissionDate":{"year":2029,"month":4,"day":2}
            }]})
        );
    }
    read(&format!("{base}/us-central1"), 501);
}
