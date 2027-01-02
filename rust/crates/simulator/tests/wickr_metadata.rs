//! Wickr inventory and labels on two existing synthetic networks.
#![cfg(feature = "aws")]
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

#[test]
fn local_labels_and_counts_are_scoped_to_the_selected_record() {
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    for (n, kind, parent, id) in [
        (1, "network", "", "12345678"),
        (2, "network", "", "12345679"),
        (3, "user", "12345678", "sample"),
        (4, "bot", "12345679", "samplebot"),
    ] {
        let arn = format!("arn:aws:wickr:us-east-1:000000000000:network/{id}");
        db.execute(
            "INSERT INTO aws_catalog_resources
           (service,region,kind,parent,id,name,arn,document,tags,seq,generation)
           VALUES ('wickr','us-east-1',?,?,?,?,?,?,'{}',?,1)",
            (
                kind,
                parent,
                id,
                format!("Sample{n}"),
                arn,
                json!({"accessLevel":"STANDARD"}).to_string(),
                n,
            ),
        )
        .unwrap();
    }
    let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
    let send = |method: &str, path: &str, body: Value, status: u16| {
        let request = http::Request::builder()
            .method(method)
            .uri(path)
            .header("host", "127.0.0.1:9000")
            .header("x-simulator-service", "wickr")
            .header("content-type", "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                serde_json::to_vec(&body).unwrap()
            })
            .unwrap();
        let response = sim.handle(request);
        assert_eq!(
            response.status(),
            status,
            "{method} {path}: {}",
            String::from_utf8_lossy(response.body())
        );
        if response.body().is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(response.body()).unwrap()
        }
    };
    let get = |path: &str| send("GET", path, Value::Null, 200);
    let page = get("/networks?maxResults=1");
    assert_eq!(page["networks"][0]["networkId"], "12345679");
    let token = page["nextToken"].as_str().unwrap();
    let next = get(&format!("/networks?nextToken={token}"));
    assert_eq!(next["networks"][0]["networkId"], "12345678");
    send(
        "GET",
        &format!("/networks?nextToken={token}&sortDirection=ASC"),
        Value::Null,
        422,
    );
    assert_eq!(get("/networks/12345678/users/count")["pending"], 1);
    assert_eq!(get("/networks/12345678/bots/count")["pending"], 0);
    assert_eq!(get("/networks/12345679/bots/count")["pending"], 1);
    assert_eq!(page["networks"][0]["migrationState"], 0);
    assert!(page["networks"][0].get("networkName").is_none());
    assert_eq!(get("/networks/12345678")["migrationState"], 0);
    assert_eq!(
        send("GET", "/networks/99999999", Value::Null, 404)["message"],
        "The network 99999999 does not exist."
    );
    let tags = "/tags/arn:aws:wickr:us-east-1:000000000000:network%2F12345678";
    send("POST", tags, json!({"tags":{"label":"first"}}), 200);
    send("POST", tags, json!({"tags":{"label":"revised"}}), 200);
    send("POST", tags, json!({"tags":{"aws:fixed":"v"}}), 422);
    send(
        "DELETE",
        &format!("{tags}?tagKeys=label&tagKeys=aws%3Afixed"),
        Value::Null,
        422,
    );
    let mut many = json!({});
    for n in 0..50 {
        many[format!("extra{n}")] = json!("x");
    }
    send("POST", tags, json!({"tags":many}), 422);
    assert_eq!(get(tags)["tags"], json!({"label":"revised"}));
    assert_eq!(get("/networks/12345679")["tags"], json!({}));
    send("DELETE", &format!("{tags}?tagKeys=label"), Value::Null, 200);
    assert_eq!(get("/networks/12345678")["tags"], json!({}));
}
