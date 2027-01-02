#![cfg(all(feature = "gcp-bigquery", not(target_family = "wasm")))]
//! HTTP lifecycle starting with an empty database and no injected resources.
use http::{Request, header};
use tenka_simulator::{NativeHost, Simulator, schema};

use serde_json::{Value, json};
fn open(dir: &tempfile::TempDir) -> impl Fn(&str, &str, Value, &str, u16) -> Value {
    let host = NativeHost::default();
    let db = schema::open(&dir.path().join("metadata.db"), &Default::default(), &host).unwrap();
    let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
    move |method: &str, path: &str, body: Value, etag: &str, status: u16| {
        let uri = format!(
            "/_simulator/providers/gcp/bigquery/v2/projects/tenkacloud-local/datasets{path}"
        );
        let mut req = Request::builder()
            .method(method)
            .uri(uri)
            .header(header::HOST, "127.0.0.1:9000")
            .header(header::CONTENT_TYPE, "application/json");
        if !etag.is_empty() {
            req = req.header(header::IF_MATCH, etag);
        }
        let reply = sim.handle(
            req.body(if body.is_null() {
                vec![]
            } else {
                serde_json::to_vec(&body).unwrap()
            })
            .unwrap(),
        );
        assert_eq!(
            reply.status(),
            status,
            "{method} {path} {}",
            String::from_utf8_lossy(reply.body())
        );
        if status == 204 {
            assert!(reply.body().is_empty());
            Value::Null
        } else {
            serde_json::from_slice::<Value>(reply.body()).unwrap()
        }
    }
}

#[test]
fn bigquery_metadata_lifecycle_across_restarts() {
    let dir = tempfile::tempdir().unwrap();
    let start = || open(&dir);
    let call = start();
    let empty = json!({"kind":"bigquery#datasetList"});
    assert_eq!(call("GET", "", Value::Null, "", 200), empty);
    let dataset =
        json!({"datasetReference":{"datasetId":"sample"},"location":"eu","friendlyName":"Example"});
    let created = call("POST", "", dataset.clone(), "", 200);
    assert_eq!(created["location"], "EU");
    assert_eq!(
        call("POST", "", dataset, "", 409)["error"]["errors"][0]["reason"],
        "duplicate"
    );
    let tag = created["etag"].as_str().unwrap();
    let updated = call(
        "PATCH",
        "/sample",
        json!({"description":"Synthetic","labels":{"team":"demo"}}),
        tag,
        200,
    );
    assert_ne!(updated["etag"], tag);
    call("PATCH", "/sample", json!({"description":"stale"}), tag, 412);
    call("PATCH", "/sample", json!({"location":"US"}), "", 400);
    assert_eq!(call("GET", "/sample", Value::Null, "", 200), updated);
    let table = |name: &str| {
        json!({"tableReference":{"datasetId":"sample","tableId":name},
        "schema":{"fields":[{"name":"number","type":"INT64","mode":"REQUIRED"}]}})
    };
    call(
        "POST",
        "/sample/tables",
        json!({"tableReference":{"tableId":"missing_schema"}}),
        "",
        400,
    );
    call("POST", "/sample/tables", table("z"), "", 200);
    let a = call("POST", "/sample/tables", table("a"), "", 200);
    assert_eq!(a["schema"]["fields"][0]["type"], "INTEGER");
    assert_eq!(a["location"], "EU");
    // A bad table reference precedes lookup, but column decoding follows it.
    let invalid_schema = json!({"schema":{"fields":"invalid"}});
    let missing = "/sample/tables/missing";
    let before = call("GET", "/sample/tables", Value::Null, "", 200);
    let expected = call("GET", missing, Value::Null, "", 404);
    assert_eq!(
        expected["error"]["message"],
        "Not found: Table tenkacloud-local:sample.missing"
    );
    assert_eq!(
        call("PATCH", missing, invalid_schema.clone(), "", 404),
        expected
    );
    call(
        "PATCH",
        missing,
        json!({"tableReference":{"tableId":"a"},"schema":{"fields":"invalid"}}),
        "",
        400,
    );
    call("PATCH", "/sample/tables/a", invalid_schema, "", 400);
    assert_eq!(call("GET", "/sample/tables", Value::Null, "", 200), before);
    assert_eq!(call("GET", "/sample/tables/a", Value::Null, "", 200), a);
    let first = call("GET", "/sample/tables?maxResults=1", Value::Null, "", 200);
    assert_eq!(first["totalItems"], 2);
    assert_eq!(first["tables"][0]["tableReference"]["tableId"], "a");
    let next = format!(
        "/sample/tables?pageToken={}",
        first["nextPageToken"].as_str().unwrap()
    );
    assert_eq!(
        call("GET", &next, Value::Null, "", 200)["tables"][0]["tableReference"]["tableId"],
        "z"
    );
    assert_eq!(
        call(
            "GET",
            "/sample/tables/a?fields=location,numRows",
            Value::Null,
            "",
            200
        ),
        json!({"location":"EU","numRows":"0"})
    );
    call("GET", "/sample/tables?all=true", Value::Null, "", 400);
    call("POST", "/sample/tables", table("a"), "", 409);
    call("GET", "/sample/tables?pageToken=bad", Value::Null, "", 400);
    let old = a["etag"].as_str().unwrap();
    let patched = call(
        "PATCH",
        "/sample/tables/a",
        json!({"description":"Example table","schema":{"fields":[
        {"name":"note","type":"STRING","description":"Optional"},
        {"name":"NUMBER","type":"INTEGER"}]}}),
        old,
        200,
    );
    assert_eq!(patched["schema"]["fields"][0]["name"], "number");
    assert_eq!(patched["schema"]["fields"][1]["description"], "Optional");
    assert_eq!(patched["numRows"], "0");
    call(
        "PATCH",
        "/sample/tables/a",
        json!({"schema":{"fields":[{"name":"number","type":"BOOL"}]}}),
        "",
        400,
    );
    call("DELETE", "/sample/tables/a", Value::Null, old, 412);
    assert_eq!(
        call("DELETE", "/sample", Value::Null, "", 400)["error"]["errors"][0]["reason"],
        "resourceInUse"
    );
    drop(call);
    let call = start();
    assert_eq!(call("GET", "/sample", Value::Null, "", 200), updated);
    assert_eq!(
        call("GET", "/sample/tables/a", Value::Null, "", 200),
        patched
    );
    call(
        "DELETE",
        "/sample/tables/a",
        Value::Null,
        patched["etag"].as_str().unwrap(),
        204,
    );
    call("GET", "/sample/tables/a", Value::Null, "", 404);
    call(
        "DELETE",
        "/sample?deleteContents=true",
        Value::Null,
        "",
        204,
    );
    drop(call);
    let call = start();
    assert_eq!(call("GET", "", Value::Null, "", 200), empty);
    call("GET", "/sample/tables/z", Value::Null, "", 404);
    call(
        "POST",
        "",
        json!({"datasetReference":{"datasetId":"sample"}}),
        "",
        200,
    );
    assert_eq!(
        call("GET", "/sample/tables", Value::Null, "", 200)["totalItems"],
        0
    );
    call("DELETE", "/sample", Value::Null, "", 204);
}

// This fixture supplies only the persisted metadata counters, never row cells.
#[test]
fn populated_metadata_is_not_deleted_directly_or_by_cascade() {
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    db.execute(
        "INSERT INTO gcp_bigquery_datasets(project,id,location,body,created,modified)
                VALUES('tenkacloud-local','example','EU','{}',1,1)",
        [],
    )
    .unwrap();
    db.execute(
        "INSERT INTO gcp_bigquery_tables(dataset,id,body,created,modified,row_count)
                VALUES(?,'example','{}',1,1,1)",
        [db.last_insert_rowid()],
    )
    .unwrap();
    let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
    for path in ["/tables/example", "?deleteContents=true"] {
        let response=sim.handle(Request::delete(format!(
                "/_simulator/providers/gcp/bigquery/v2/projects/tenkacloud-local/datasets/example{path}"
            )).header(header::HOST,"127.0.0.1:9000").body(Vec::new()).unwrap());
        assert_eq!(response.status(), 501);
    }
}

#[test]
fn typed_rows_are_atomic_and_survive_reopen() {
    let dir = tempfile::tempdir().unwrap();
    let call = open(&dir);
    let table = "/sample/tables/measurements";
    let insert = "/sample/tables/measurements/insertAll";
    let list = "/sample/tables/measurements/data";
    call(
        "POST",
        "",
        json!({"datasetReference":{"datasetId":"sample"}}),
        "",
        200,
    );
    let mut fields = json!([
        {"name":"id","type":"INT64","mode":"REQUIRED"},
        {"name":"label","type":"STRING"},
        {"name":"amount","type":"FLOAT64"},
        {"name":"ok","type":"BOOL"},
        {"name":"day","type":"DATE"},
        {"name":"time","type":"TIMESTAMP"}
    ]);
    let created = call(
        "POST",
        "/sample/tables",
        json!({"tableReference":{"tableId":"measurements"},"schema":{"fields":fields}}),
        "",
        200,
    );
    let valid = json!({"insertId":"first","json":{"ID":"42","label":"abc","amount":1.25,"ok":true,"day":"2024-2-29","time":"1970-01-01T00:00:01.000123Z"}});
    let bad = json!({"json":{"id":"bad"}});
    let errors = call("POST", insert, json!({"rows":[valid,bad]}), "", 200);
    assert_eq!(errors["insertErrors"][0]["errors"][0]["reason"], "stopped");
    assert_eq!(errors["insertErrors"][1]["errors"][0]["location"], "id");
    assert_eq!(call("GET", list, Value::Null, "", 200)["totalRows"], "0");
    let second = json!({"json":{"id":43,"other":"ignored"}});
    let partial = call(
        "POST",
        insert,
        json!({"rows":[valid,valid,bad,second],"skipInvalidRows":true,"ignoreUnknownValues":true}),
        "",
        200,
    );
    assert_eq!(partial["insertErrors"].as_array().unwrap().len(), 1);
    assert_eq!(partial["insertErrors"][0]["index"], 2);
    let state = call("GET", table, Value::Null, "", 200);
    assert_eq!(state["numRows"], "2");
    assert_eq!(state["numBytes"], "46");
    assert_eq!(state["etag"], created["etag"]);
    let first = call(
        "GET",
        &format!("{list}?maxResults=1&formatOptions.useInt64Timestamp=true"),
        Value::Null,
        "",
        200,
    );
    assert_eq!(
        first["rows"],
        json!([{"f":[{"v":"42"},{"v":"abc"},{"v":"1.25"},{"v":"true"},{"v":"2024-02-29"},{"v":"1000123"}]}])
    );
    let token = first["pageToken"].as_str().unwrap();
    drop(call);
    let call = open(&dir);
    assert_eq!(
        call("POST", insert, json!({"rows":[valid]}), "", 200),
        json!({"kind":"bigquery#tableDataInsertAllResponse"})
    );
    let page = call(
        "GET",
        &format!("{list}?pageToken={token}"),
        Value::Null,
        "",
        200,
    );
    assert_eq!(page["totalRows"], "2");
    assert_eq!(page["rows"][0]["f"][0]["v"], "43");
    assert_eq!(page["rows"][0]["f"][1], json!({"v":null}));
    assert!(page.get("pageToken").is_none());
    call(
        "GET",
        &format!("{list}?pageToken={token}&startIndex=1"),
        Value::Null,
        "",
        400,
    );
    assert_eq!(
        call("GET", &format!("{list}?startIndex=1"), Value::Null, "", 200),
        page
    );
    fields
        .as_array_mut()
        .unwrap()
        .push(json!({"name":"note","type":"STRING"}));
    call("PATCH", table, json!({"schema":{"fields":fields}}), "", 200);
    let updated = call("GET", list, Value::Null, "", 200);
    assert_eq!(updated["rows"][0]["f"][6], json!({"v":null}));
    assert_eq!(updated["rows"][0]["f"][5]["v"], "1.000123");
    // Two stored rows leave room for 9,998. The final row must roll back the batch.
    let batch = vec![json!({"json":{"id":1}}); 9_999];
    let rejected = call("POST", insert, json!({"rows":batch}), "", 403);
    assert_eq!(rejected["error"]["errors"][0]["reason"], "quotaExceeded");
    assert_eq!(call("GET", table, Value::Null, "", 200)["numRows"], "2");
    call("DELETE", table, Value::Null, "", 501);
    call(
        "DELETE",
        "/sample?deleteContents=true",
        Value::Null,
        "",
        501,
    );
    assert_eq!(call("GET", list, Value::Null, "", 200), updated);
}
