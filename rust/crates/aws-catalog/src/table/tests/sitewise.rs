use super::*;
use std::cell::Cell;
const MODEL: &str = "11111111-1111-4111-8111-111111111111";
const HIER: &str = "22222222-2222-4222-8222-222222222222";
const PARENT: &str = "33333333-3333-4333-8333-333333333333";
const CHILD: &str = "44444444-4444-4444-8444-444444444444";

fn requests<'a>(
    db: &'a Connection,
    clock: &'a Cell<i64>,
) -> impl FnMut(&str, &str, Value, u16) -> Value + 'a {
    let service = crate::load("iotsitewise").unwrap().with_service_checks();
    for name in [
        "BatchPutAssetPropertyValue",
        "GetAssetPropertyValue",
        "GetAssetPropertyValueHistory",
    ] {
        assert!(!supported(&service, name))
    }
    let index = Index::new(vec![service]).unwrap();
    let mut rng = Random(0);
    move |method, path, body, status| {
        let req = Request::builder()
            .method(method)
            .uri(path)
            .header("x-simulator-service", "iotsitewise")
            .header("content-type", "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                serde_json::to_vec(&body).unwrap()
            })
            .unwrap();
        let d = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "user",
        };
        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH + time::Duration::milliseconds(clock.get()),
                entropy: &mut rng,
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            status,
            "{method} {path}: {}",
            String::from_utf8_lossy(rep.body())
        );
        if rep.body().is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(rep.body()).unwrap()
        }
    }
}
#[test]
fn definitions_and_links_from_empty_store() {
    let db = store::testing::db();
    let now = Cell::new(0);
    let mut send = requests(&db, &now);
    let model = json!({"assetModelName":"Orchard","assetModelId":MODEL,"assetModelDescription":"sample","clientToken":"55555555-5555-4555-8555-555555555555","assetModelHierarchies":[{"name":"fruit","id":HIER,"childAssetModelId":MODEL}]});
    let created = send("POST", "/asset-models", model.clone(), 202);
    assert_eq!(created["assetModelStatus"]["state"], "CREATING");
    assert_eq!(created, send("POST", "/asset-models", model.clone(), 202));
    let model_path = format!("/asset-models/{MODEL}");
    let create = |id: &str, name: &str| json!({"assetModelId":MODEL,"assetId":id,"assetName":name});
    now.set(1999);
    send("POST", "/assets", create(PARENT, "tree"), 409);
    now.set(2000);
    let replay = send("POST", "/asset-models", model, 202);
    assert_eq!(replay["assetModelStatus"]["state"], "ACTIVE");
    let m = send("GET", &model_path, Value::Null, 200);
    assert_eq!(m["assetModelHierarchies"][0]["id"], HIER);
    assert_eq!(m["assetModelDescription"], "sample");
    assert_eq!(
        send("GET", "/asset-models", Value::Null, 200)["assetModelSummaries"][0]["id"],
        MODEL
    );
    for (id, name) in [(PARENT, "tree"), (CHILD, "apple")] {
        assert_eq!(
            send("POST", "/assets", create(id, name), 202)["assetId"],
            id
        );
    }
    let parent = format!("/assets/{PARENT}");
    let child = format!("/assets/{CHILD}");
    let link = json!({"childAssetId":CHILD,"hierarchyId":HIER});
    send("POST", &format!("{parent}/associate"), link.clone(), 409);
    now.set(4000);
    let a = send("GET", &parent, Value::Null, 200);
    assert_eq!(a["assetStatus"]["state"], "ACTIVE");
    assert_eq!(a["assetHierarchies"][0], json!({"name":"fruit","id":HIER}));
    send("POST", &format!("{parent}/associate"), link.clone(), 200);
    send("POST", &format!("{parent}/associate"), link.clone(), 409);
    send(
        "POST",
        &format!("{child}/associate"),
        json!({"childAssetId":PARENT,"hierarchyId":HIER}),
        400,
    );
    let roots = send("GET", "/assets?filter=TOP_LEVEL", Value::Null, 200);
    assert_eq!(roots["assetSummaries"].as_array().unwrap().len(), 1);
    assert_eq!(roots["assetSummaries"][0]["id"], PARENT);
    let children = send("GET", &format!("{parent}/hierarchies"), Value::Null, 200);
    assert_eq!(children["assetSummaries"][0]["id"], CHILD);
    let parents = send(
        "GET",
        &format!("{child}/hierarchies?traversalDirection=PARENT"),
        Value::Null,
        200,
    );
    assert_eq!(parents["assetSummaries"][0]["id"], PARENT);
    let path = format!("/assets?assetModelId={MODEL}&maxResults=1");
    let page = send("GET", &path, Value::Null, 200);
    let token = page["nextToken"].as_str().unwrap();
    assert_eq!(
        send(
            "GET",
            &format!("{path}&nextToken={token}"),
            Value::Null,
            200
        )["assetSummaries"][0]["id"],
        CHILD
    );
    send("DELETE", &model_path, Value::Null, 409);
    send("DELETE", &child, Value::Null, 409);
    send("POST", &format!("{parent}/disassociate"), link, 200);
    for path in [&parent, &child] {
        assert_eq!(
            send("DELETE", path, Value::Null, 202)["assetStatus"]["state"],
            "DELETING"
        );
    }
    send("DELETE", &model_path, Value::Null, 202);
    send("GET", &model_path, Value::Null, 404);
}

#[test]
fn hierarchy_limits_references_and_scoped_tokens() {
    let db = store::testing::db();
    let now = Cell::new(0);
    let mut send = requests(&db, &now);
    let child = json!({"assetModelName":"Leaf","assetModelId":MODEL,"clientToken":HIER});
    let created = send("POST", "/asset-models", child.clone(), 202);
    send(
        "POST",
        "/asset-models",
        json!({"assetModelName":"Different","clientToken":HIER}),
        400,
    );
    let dup = send(
        "POST",
        "/asset-models",
        json!({"assetModelName":"Leaf"}),
        409,
    );
    assert_eq!(dup["resourceId"], MODEL);
    assert_eq!(dup["resourceArn"], created["assetModelArn"]);
    let parent = |n| json!({"assetModelName":"Root","assetModelHierarchies":(0..n).map(|i|json!({"name":format!("branch{i}"),"childAssetModelId":MODEL})).collect::<Vec<_>>()});
    send("POST", "/asset-models", parent(31), 410);
    send(
        "POST",
        "/asset-models",
        json!({"assetModelName":"Root","assetModelHierarchies":[{"name":"branch","childAssetModelId":CHILD}]}),
        404,
    );
    let root = send("POST", "/asset-models", parent(30), 202);
    let list = send("GET", "/asset-models?maxResults=1", Value::Null, 200);
    let token = list["nextToken"].as_str().unwrap();
    send(
        "GET",
        &format!("/assets?filter=TOP_LEVEL&nextToken={token}"),
        Value::Null,
        400,
    );
    send("GET", "/assets", Value::Null, 400);
    send("GET", "/asset-models?maxResults=251", Value::Null, 400);
    let path = format!("/asset-models/{MODEL}");
    send("DELETE", &path, Value::Null, 409);
    send(
        "DELETE",
        &format!("/asset-models/{}", root["assetModelId"].as_str().unwrap()),
        Value::Null,
        202,
    );
    send("DELETE", &path, Value::Null, 202);
    send("POST", "/asset-models", child, 400);
    assert_eq!(
        send("GET", "/asset-models", Value::Null, 200)["assetModelSummaries"],
        json!([])
    );
}

#[test]
fn exhausted_token_budget_rolls_back_creation() {
    let db = store::testing::db();
    db.execute_batch("WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<10000)
 INSERT INTO aws_catalog_idempotency SELECT 'iotsitewise','us-east-1','CreateAssetModel',printf('old-%d',i),'old','old',0 FROM n").unwrap();
    let now = Cell::new(0);
    let mut send = requests(&db, &now);
    let request = json!({"assetModelName":"Leaf","clientToken":HIER});
    send("POST", "/asset-models", request.clone(), 410);
    assert_eq!(
        send("GET", "/asset-models", Value::Null, 200)["assetModelSummaries"],
        json!([])
    );
    now.set(86_400_000);
    send("POST", "/asset-models", request, 202);
}

#[test]
fn unsupported_create_fields_do_not_create_a_model() {
    let db = store::testing::db();
    let now = Cell::new(0);
    let mut send = requests(&db, &now);
    send(
        "POST",
        "/asset-models",
        json!({"assetModelName":"local","tags":{"team":"blue"}}),
        501,
    );
    send(
        "POST",
        "/asset-models",
        json!({"assetModelName":"local","assetModelProperties":[{"name":"category","dataType":"STRING","type":{"attribute":{}}}]}),
        501,
    );
    send(
        "POST",
        "/asset-models",
        json!({"assetModelName":"local","assetModelId":"00000000-0000-0000-0000-000000000000"}),
        400,
    );
    assert_eq!(
        send("GET", "/asset-models", Value::Null, 200)["assetModelSummaries"],
        json!([])
    );
}
