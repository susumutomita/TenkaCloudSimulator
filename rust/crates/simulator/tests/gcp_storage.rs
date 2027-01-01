#![cfg(all(feature = "gcp-storage", not(target_family = "wasm")))]
//! Cloud Storage, each step after a new start.
use http::{HeaderMap, Request};
use serde_json::{Value, json};
use tenka_sim_gcp::storage::{self, Unread, Unwritten};
use tenka_simulator::{NativeHost, Simulator, schema};

const B: &str = "/storage/v1/b";
const U: &str = "/upload/storage/v1/b";

struct State(tempfile::TempDir);

struct Answer {
    code: u16,
    headers: HeaderMap,
    body: Vec<u8>,
}

impl Answer {
    fn json(&self) -> Value {
        serde_json::from_slice(&self.body).unwrap_or_default()
    }
    fn header(&self, name: &str) -> &str {
        self.headers[name].to_str().unwrap()
    }
}

impl State {
    fn new() -> Self {
        let state = Self(tempfile::tempdir().unwrap());
        for name in ["first-b", "second-b"] {
            let made = state.json(
                "POST",
                &format!("{B}?project=tenkacloud-local"),
                json!({"name": name}),
            );
            assert_eq!((made.code, &made.json()["id"]), (200, &json!(name)));
        }
        state
    }
    fn send(&self, method: &str, path: &str, headers: &[(&str, &str)], body: &[u8]) -> Answer {
        let host = NativeHost::default();
        let path_of = self.0.path().join("state.db");
        let db = schema::open(&path_of, &Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let mut request = Request::builder()
            .method(method)
            .uri(format!("/_simulator/providers/gcp{path}"))
            .header("host", "127.0.0.1:9000");
        for (name, value) in headers {
            request = request.header(*name, *value);
        }
        let (parts, body) = sim
            .handle(request.body(body.to_vec()).unwrap())
            .into_parts();
        Answer {
            code: parts.status.as_u16(),
            headers: parts.headers,
            body,
        }
    }
    fn json(&self, method: &str, path: &str, body: Value) -> Answer {
        let body = body.to_string();
        self.send(
            method,
            path,
            &[("content-type", "application/json")],
            body.as_bytes(),
        )
    }
    fn get(&self, path: &str) -> Answer {
        self.send("GET", path, &[], b"")
    }
    fn put(&self, bucket: &str, name: &str, data: &[u8]) -> Value {
        let path = format!("{U}/{bucket}/o?uploadType=media&name={name}");
        let stored = self.send("POST", &path, &[("content-type", "text/plain")], data);
        assert_eq!(stored.code, 200, "{}", stored.json());
        stored.json()
    }
}

#[test]
fn an_object_is_stored_read_in_ranges_and_changed_under_conditions() {
    let state = State::new();
    let stored = state.put("first-b", "dir%2Fa%20b.txt", b"0123456789");
    assert_eq!(
        (&stored["size"], &stored["generation"]),
        (&json!("10"), &json!("1"))
    );
    let path = format!("{B}/first-b/o/dir%2Fa%20b.txt");
    let all = state.get(&format!("{path}?alt=media"));
    assert_eq!((all.code, &all.body[..]), (200, &b"0123456789"[..]));
    assert_eq!(
        all.header("content-disposition"),
        "attachment; filename=\"a b.txt\""
    );
    assert_eq!(
        all.header("content-security-policy"),
        "default-src 'none'; sandbox"
    );
    let part = state.send(
        "GET",
        &format!("{path}?alt=media"),
        &[("range", "bytes=-3")],
        b"",
    );
    assert_eq!((part.code, &part.body[..]), (206, &b"789"[..]));
    assert_eq!(part.header("content-range"), "bytes 7-9/10");
    let outside = state.send(
        "GET",
        &format!("{path}?alt=media"),
        &[("range", "bytes=10-")],
        b"",
    );
    assert_eq!(
        (outside.code, outside.header("content-range")),
        (416, "bytes */10")
    );

    let change = json!({"metadata": {"k": "v"}, "contentType": null});
    let changed = state.json(
        "PATCH",
        &format!("{path}?ifMetagenerationMatch=1"),
        change.clone(),
    );
    assert_eq!(changed.json()["metageneration"], "2");
    assert_eq!(changed.json()["contentType"], "application/octet-stream");
    let stale = state.json("PATCH", &format!("{path}?ifMetagenerationMatch=1"), change);
    assert_eq!(
        (stale.code, &stale.json()["error"]["errors"][0]["reason"]),
        (412, &json!("conditionNotMet"))
    );
    let unknown = state.json("PATCH", &path, json!({"temporaryHold": true}));
    assert_eq!(
        unknown.json()["error"]["message"],
        "The simulator does not support the field \"temporaryHold\"."
    );

    let batch = state.send("POST", "/batch/storage/v1", &[], b"");
    assert_eq!(
        (batch.code, &batch.json()["error"]["message"]),
        (
            501,
            &json!("The simulator does not serve batch requests. Send each request on its own.")
        )
    );

    // A copy keeps the type and the metadata of its source.
    let copied = state.json(
        "POST",
        &format!("{path}/rewriteTo/b/second-b/o/c"),
        json!({}),
    );
    assert_eq!(copied.json()["resource"]["metadata"], json!({"k": "v"}));
    assert_eq!(
        state
            .json("DELETE", &format!("{B}/second-b"), Value::Null)
            .code,
        409
    );
    assert_eq!(
        state
            .send("DELETE", &format!("{B}/second-b/o/c"), &[], b"")
            .code,
        204
    );
    assert_eq!(
        state
            .send("DELETE", &format!("{B}/second-b"), &[], b"")
            .code,
        204
    );
    assert_eq!(state.get(&format!("{B}/second-b")).code, 404);
}

#[test]
fn uploads_of_two_parts_and_in_pieces_give_the_same_object() {
    let state = State::new();
    let form = b"--x\r\nContent-Type: application/json\r\n\r\n{\"name\":\"form\",\"metadata\":{\"a\":\"1\"}}\r\n--x\r\nContent-Type: image/png\r\n\r\n\x89\r\n--xy\r\n--x--";
    let kind = [("content-type", "multipart/related; boundary=x")];
    let path = format!("{U}/first-b/o?uploadType=multipart");
    let whole = state.send("POST", &path, &kind, form).json();
    assert_eq!(
        (&whole["contentType"], &whole["size"]),
        (&json!("image/png"), &json!("7"))
    );
    assert_eq!(
        state
            .send("POST", &path, &kind, &form[..form.len() - 2])
            .code,
        400
    );

    let begun = state.json(
        "POST",
        &format!("{U}/first-b/o?uploadType=resumable&name=pieces"),
        json!({"contentType": "image/png"}),
    );
    let link = begun
        .header("location")
        .split_once("/providers/gcp")
        .unwrap()
        .1
        .to_owned();
    let unit = vec![b'z'; 256 << 10];
    let first = state.send(
        "PUT",
        &link,
        &[("content-range", "bytes 0-262143/*")],
        &unit,
    );
    assert_eq!((first.code, first.header("range")), (308, "bytes=0-262143"));
    let gap = state.send(
        "PUT",
        &link,
        &[("content-range", "bytes 262145-262145/262146")],
        b"!",
    );
    assert_eq!(gap.code, 400);
    // The last piece may repeat bytes that were received.
    let last = [
        ("content-range", "bytes 262143-262144/262145"),
        ("x-goog-meta-By", "me"),
    ];
    let stored = state.send("PUT", &link, &last, b"?!");
    assert_eq!(
        (stored.code, &stored.json()["metadata"]),
        (200, &json!({"by": "me"}))
    );
    assert_eq!(
        state
            .send("PUT", &link, &[("content-range", "bytes */*")], b"")
            .json(),
        stored.json()
    );
    let data = state.get(&format!("{B}/first-b/o/pieces?alt=media")).body;
    assert_eq!((data.len(), &data[262_142..]), (262_145, &b"zz!"[..]));
    assert_eq!(state.send("DELETE", &link, &[], b"").code, 400);
}

#[test]
fn a_list_groups_names_and_goes_on_from_its_token() {
    let state = State::new();
    for name in ["a", "b%2F1", "b%2F2", "c"] {
        state.put("first-b", name, b"");
    }
    let list =
        format!("{B}/first-b/o?delimiter=/&maxResults=2&fields=items,prefixes,nextPageToken");
    let first = state.get(&list).json();
    assert_eq!(
        (&first["items"][0]["name"], &first["prefixes"]),
        (&json!("a"), &json!(["b/"]))
    );
    let token = first["nextPageToken"].as_str().unwrap();
    let second = state.get(&format!("{list}&pageToken={token}")).json();
    assert_eq!(
        (&second["items"][0]["name"], &second["nextPageToken"]),
        (&json!("c"), &Value::Null)
    );
    assert_eq!(
        state
            .get(&format!("{B}/second-b/o?delimiter=/&pageToken={token}"))
            .code,
        400
    );
}

#[test]
fn other_services_read_and_write_the_objects_of_the_project() {
    let state = State::new();
    state.put("first-b", "in%2F1", b"source");
    let mut db = rusqlite::Connection::open(state.0.path().join("state.db")).unwrap();
    assert_eq!(
        storage::read_project_object(&db, "first-b", "in/1", 6).unwrap(),
        b"source"
    );
    assert!(matches!(
        storage::read_project_object(&db, "first-b", "in/1", 5),
        Err(Unread::TooLarge)
    ));
    assert!(matches!(
        storage::read_project_object(&db, "first-b", "in/2", 5),
        Err(Unread::Missing)
    ));
    let tx = db.transaction().unwrap();
    let write = |bucket, name| {
        storage::write_project_text(&tx, &NativeHost::default(), bucket, name, b"out")
    };
    write("first-b", "in/2").unwrap();
    assert!(matches!(write("first-b", ".."), Err(Unwritten::Refused)));
    assert!(matches!(write("none", "a"), Err(Unwritten::NoBucket)));
    tx.commit().unwrap();
    let names = storage::list_project_objects(&db, "first-b", "in/").unwrap();
    assert_eq!(names, [("in/1".to_owned(), 6), ("in/2".to_owned(), 3)]);
    assert_eq!(
        state.get(&format!("{B}/first-b/o/in%2F2")).json()["contentType"],
        "text/plain"
    );
}
