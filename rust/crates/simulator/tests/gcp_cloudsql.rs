#![cfg(all(feature = "gcp-cloudsql", not(target_family = "wasm")))]
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};
#[test]
fn window_and_labels_merge_without_changing_other_settings() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("orders.db");
    let call = |method: &str, suffix: &str, body: Value, status: u16| {
        let host = NativeHost::default();
        let db = schema::open(&path, &Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let base = "/_simulator/providers/gcp/sqladmin/v1/projects/tenkacloud-local/instances";
        let request = Request::builder()
            .method(method)
            .uri(format!("{base}{suffix}"))
            .header(header::HOST, "127.0.0.1:9000")
            .header(header::CONTENT_TYPE, "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                body.to_string().into_bytes()
            })
            .unwrap();
        let reply = sim.handle(request);
        let v: Value = serde_json::from_slice(reply.body()).unwrap();
        assert_eq!(reply.status(), status, "{method} {suffix} {v}");
        v
    };
    let get = || call("GET", "/orders", Value::Null, 200);
    call(
        "POST",
        "",
        json!({"name":"orders","databaseVersion":"POSTGRES_15","settings":{"tier":"db-custom-1-3840","userLabels":{"team":"red","stage":"dev"},"maintenanceWindow":{"day":4,"hour":1}}}),
        200,
    );
    call(
        "PATCH",
        "/orders",
        json!({"settings":{"userLabels":{"stage":null,"region":"east"},"maintenanceWindow":{"updateTrack":"stable"}}}),
        200,
    );
    let saved = get();
    assert_eq!(call("GET", "", Value::Null, 200)["items"][0], saved);
    assert_eq!(
        saved["settings"]["userLabels"],
        json!({"team":"red","region":"east"})
    );
    assert_eq!(
        saved["settings"]["maintenanceWindow"],
        json!({"kind":"sql#maintenanceWindow","day":4,"hour":1,"updateTrack":"stable"})
    );
    assert_eq!(saved["settings"]["settingsVersion"], "2");
    call(
        "PATCH",
        "/orders",
        json!({"settings":{"settingsVersion":"1","userLabels":null}}),
        412,
    );
    call(
        "PATCH",
        "/orders",
        json!({"settings":{"maintenanceWindow":{"hour":25}}}),
        400,
    );
    call(
        "PATCH",
        "/orders",
        json!({"settings":{"userLabels":{"Invalid":"bad"}}}),
        400,
    );
    let labels: serde_json::Map<_, _> =
        (0..51).map(|i| (format!("label{i}"), json!("x"))).collect();
    let refused = call(
        "PATCH",
        "/orders",
        json!({"settings":{"userLabels":labels}}),
        400,
    );
    assert_eq!(
        refused["error"]["message"],
        "An instance has at most 50 user labels."
    );
    assert_eq!(get(), saved);
    call(
        "PATCH",
        "/orders",
        json!({"settings":{"userLabels":null,"maintenanceWindow":null}}),
        200,
    );
    let final_state = get();
    assert!(final_state["settings"].get("userLabels").is_none());
    assert!(final_state["settings"].get("maintenanceWindow").is_none());
    assert_eq!(final_state["settings"]["tier"], "db-custom-1-3840");
    call("DELETE", "/orders", Value::Null, 200);
    call("GET", "/orders", Value::Null, 404);
    call("DELETE", "/orders", Value::Null, 404);
    assert_eq!(call("GET", "", Value::Null, 200)["items"], json!([]));
}
