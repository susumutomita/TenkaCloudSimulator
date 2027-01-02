#![cfg(all(feature = "gcp-datastudio", not(target_family = "wasm")))]
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

#[test]
fn search_and_reversible_trash_keep_synthetic_documents_across_reopens() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("studio.db");
    let open = || schema::open(&path, &Default::default(), &NativeHost::default()).unwrap();
    let call = |method: &str, route: &str, status: u16| {
        let sim = Simulator::development(
            NativeHost::default(),
            "127.0.0.1:9000".parse().unwrap(),
            open(),
        )
        .unwrap();
        let reply = sim.handle(
            Request::builder()
                .method(method)
                .uri(format!("/_simulator/providers/gcp/datastudio/v1/{route}"))
                .header(header::HOST, "127.0.0.1:9000")
                .body(vec![])
                .unwrap(),
        );
        let value: Value = serde_json::from_slice(reply.body()).unwrap();
        assert_eq!(reply.status(), status, "{route} {value}");
        value
    };
    let search = "assets:search?assetTypes=REPORT";
    call("GET", search, 403);
    {
        let db = open();
        db.execute("INSERT INTO gcp_datastudio_users(project,email) VALUES('tenkacloud-local','analyst@example.invalid')",[]).unwrap();
        for name in ["budget", "sales"] {
            let doc = json!({"name":name,"assetType":"REPORT","title":name,"owner":"analyst@example.invalid","creator":"analyst@example.invalid","trashed":false,"revision":3,"createTime":"2026-11-01T00:00:00Z","updateTime":"2026-11-01T00:00:00Z"});
            db.execute("INSERT INTO gcp_datastudio_assets(project,name,document) VALUES('tenkacloud-local',?,?)",rusqlite::params![name,doc.to_string().into_bytes()]).unwrap();
        }
    }
    let page = call("GET", &format!("{search}&pageSize=1"), 200);
    assert_eq!(page["assets"][0]["name"], "budget");
    let token = page["nextPageToken"].as_str().unwrap();
    assert_eq!(
        call("GET", &format!("{search}&pageToken={token}"), 200)["assets"][0]["name"],
        "sales"
    );
    call(
        "GET",
        &format!("{search}&title=other&pageToken={token}"),
        400,
    );
    call("GET", "assets:search", 400);
    call("GET", &format!("{search}&includeTrashed=maybe"), 400);
    call("GET", &format!("{search}&orderBy=invalid"), 400);
    call("POST", "assets/missing:undelete", 404);
    let filtered = call("GET", &format!("{search}&title=sales+owner:me"), 200);
    assert_eq!(filtered["assets"][0]["name"], "sales");
    let page2 = call(
        "GET",
        &format!("{search}&pageSize=1&pageToken={token}"),
        200,
    );
    let back = page2["previousPageToken"].as_str().unwrap();
    assert_eq!(
        call("GET", &format!("{search}&pageSize=1&pageToken={back}"), 200),
        page
    );
    call("DELETE", "assets/missing", 404);
    assert_eq!(call("DELETE", "assets/sales", 200)["trashed"], true);
    assert_eq!(
        call("GET", search, 200)["assets"].as_array().unwrap().len(),
        1
    );
    assert_eq!(
        call("GET", &format!("{search}&includeTrashed=true"), 200)["assets"][0]["name"],
        "sales"
    );
    assert_eq!(call("POST", "assets/sales:undelete", 200)["trashed"], false);
    let row = call("GET", &format!("{search}&title=sales"), 200);
    assert_eq!(row["assets"][0]["createTime"], "2026-11-01T00:00:00Z");
    let raw: Vec<u8> = open()
        .query_row(
            "SELECT document FROM gcp_datastudio_assets WHERE name='sales'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(
        serde_json::from_slice::<Value>(&raw).unwrap()["revision"],
        3
    );
}
