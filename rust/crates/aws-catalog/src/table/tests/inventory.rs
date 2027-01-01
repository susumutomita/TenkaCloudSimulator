use super::{storage::fixture, *};

fn seed(db: &Connection, model: &str, kind: &str, id: &str, seq: i64, document: Value) -> String {
    let (region, arn) = match model {
        "globalaccelerator" => (
            "aws-global",
            format!("arn:aws:globalaccelerator::000000000000:accelerator/{id}"),
        ),
        "appsync" => (
            "us-east-1",
            format!("arn:aws:appsync:us-east-1:000000000000:apis/{id}"),
        ),
        "eks" => (
            "us-east-1",
            format!("arn:aws:eks:us-east-1:000000000000:cluster/{id}"),
        ),
        _ => (
            "us-east-1",
            format!("arn:aws:elemental-inference:us-east-1:000000000000:{kind}/{id}"),
        ),
    };
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: model.into(),
            region: region.into(),
            kind: kind.into(),
            id: id.into(),
            name: id.into(),
            arn: arn.clone(),
            seq,
            document: crate::attach::document(&document).unwrap(),
            tags: BTreeMap::from([("team".into(), "blue".into())]),
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    arn
}

fn get(service: &str, path: &str) -> Request<Vec<u8>> {
    Request::get(path)
        .header("x-simulator-service", service)
        .body(vec![])
        .unwrap()
}

#[test]
fn elemental_inventory_derives_display_status_without_changing_rows() {
    let db = store::testing::db();
    let model = "elementalinference";
    let mut dispatch = fixture(model, &db);
    let mut read = |path: &str| dispatch(get("elemental-inference", path), 200);
    let arn = seed(
        &db,
        model,
        "dictionary",
        "abc",
        1,
        json!({"name":"words","id":"abc","references":[{}],"status":"CREATING"}),
    );
    seed(
        &db,
        model,
        "function",
        "def",
        2,
        json!({"name":"example","status":"CREATING"}),
    );
    seed(
        &db,
        model,
        "feed",
        "ghi",
        3,
        json!({"name":"live","status":"CREATING"}),
    );
    seed(&db, model, "questionSet", "jkl", 4, json!({"name":"demo"}));
    assert_eq!(read("/v1/dictionary/abc")["status"], "REFERENCED");
    assert_eq!(
        read("/v1/dictionaries")["dictionaries"][0]["status"],
        "REFERENCED"
    );
    assert_eq!(read("/v1/functions")["functions"][0]["status"], "AVAILABLE");
    assert_eq!(read("/v1/feeds")["feeds"][0]["status"], "AVAILABLE");
    assert_eq!(read("/v1/question-sets")["questionSets"][0]["name"], "demo");
    let stored = store::read::find_arn(&db, model, &arn).unwrap();
    assert_eq!(crate::attach::text(&stored.document, "status"), "CREATING");
    let service = crate::load(model).unwrap().with_service_checks();
    for name in [
        "GetFeed",
        "ListScheduleActions",
        "GetFunction",
        "CreateDictionary",
    ] {
        assert!(!supported(&service, name));
    }
}

#[test]
fn appsync_tags_only() {
    let db = store::testing::db();
    let arn = seed(
        &db,
        "appsync",
        "graphqlApi",
        "abcdefghijklmnopqrstuvwxyz",
        1,
        json!({}),
    );
    let escaped = arn.replace(':', "%3A").replace('/', "%2F");
    let mut dispatch = fixture("appsync", &db);
    assert_eq!(
        dispatch(get("appsync", &format!("/v1/tags/{escaped}")), 200),
        json!({"tags":{"team":"blue"}})
    );
    let service = crate::load("appsync").unwrap().with_service_checks();
    assert!(!supported(&service, "TagResource"));
}

#[test]
fn accelerator_inventory_uses_global_rows() {
    let db = store::testing::db();
    let model = "globalaccelerator";
    let mut dispatch = fixture(model, &db);
    let mut send = |name: &str, body: Value| {
        dispatch(
            Request::post("/")
                .header(
                    "x-amz-target",
                    format!("GlobalAccelerator_V20180706.{name}"),
                )
                .header("x-simulator-region", "us-west-2")
                .header("content-type", "application/x-amz-json-1.1")
                .body(body.to_string().into_bytes())
                .unwrap(),
            200,
        )
    };
    for (seq, kind, prefix) in [
        (1, "accelerator", ""),
        (2, "customRoutingAccelerator", "CustomRouting"),
    ] {
        let arn = seed(&db, model, kind, kind, seq, json!({"Name":kind}));
        assert_eq!(
            send(&format!("List{prefix}Accelerators"), json!({}))["Accelerators"][0]["Name"],
            kind
        );
        assert_eq!(
            send(
                &format!("Describe{prefix}Accelerator"),
                json!({"AcceleratorArn":arn})
            )["Accelerator"]["Name"],
            kind
        );
        assert_eq!(
            send("ListTagsForResource", json!({"ResourceArn":arn}))["Tags"],
            json!([{"Key":"team","Value":"blue"}])
        );
    }
    assert!(!supported(&crate::load(model).unwrap(), "DescribeListener"));
}

#[test]
fn cluster_names_page_past_expired_records() {
    let db = store::testing::db();
    seed(&db, "eks", "cluster", "a", 1, json!({}));
    seed(
        &db,
        "eks",
        "cluster",
        "b",
        3,
        json!({"simulatorDeleteAt":"1969-12-31T23:59:55Z"}),
    );
    seed(
        &db,
        "eks",
        "cluster",
        "c",
        7,
        json!({"simulatorDeleteAt":"1969-12-31T23:59:56Z"}),
    );
    let mut send = fixture("eks", &db);
    let page = send(get("eks", "/clusters?include=all&maxResults=1"), 200);
    assert_eq!(page["clusters"], json!(["a"]));
    let token = page["nextToken"].as_str().unwrap();
    assert_eq!(
        send(get("eks", &format!("/clusters?nextToken={token}")), 200),
        json!({"clusters":["c"]})
    );
    send(get("eks", "/clusters?include=other"), 400);
    send(get("eks", "/clusters?nextToken=bad"), 400);
}
